package rundown

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/dotwaffle/beamers/internal/auth"
	"github.com/dotwaffle/beamers/internal/authz"
	"github.com/dotwaffle/beamers/internal/command"
	"github.com/dotwaffle/beamers/internal/displayviews"
	"github.com/dotwaffle/beamers/internal/revisioncache"
	"github.com/dotwaffle/beamers/internal/store"
)

var (
	// ErrPublishSelection means Preview cannot form a dependency-valid selection.
	ErrPublishSelection = errors.New("Publish selection is invalid")
	// ErrStalePreview means Publish confirmation no longer matches current state.
	ErrStalePreview = errors.New("Publish Preview is stale")
)

// PublishPreviewInput requests dependency closure for effective Draft Changes.
type PublishPreviewInput struct {
	EventID   int   `json:"event_id"`
	ChangeIDs []int `json:"change_ids,omitempty"`
}

// PublishPreview binds one normalized selection to exact Rundown revisions.
type PublishPreview struct {
	DraftRevision         int           `json:"draft_revision"`
	PublishedRevision     int           `json:"published_revision"`
	ChangeIDs             []int         `json:"change_ids"`
	AutoIncludedChangeIDs []int         `json:"auto_included_change_ids,omitempty"`
	Changes               []DraftChange `json:"changes"`
	Fingerprint           string        `json:"fingerprint"`
	ValidationFailures    []string      `json:"validation_failures,omitempty"`
	AffectedStructure     []string      `json:"affected_structure,omitempty"`
	AffectedLanes         []string      `json:"affected_lanes,omitempty"`
	AffectedDisplays      []string      `json:"affected_displays,omitempty"`
	// AffectedDisplayIDs gives the IDs of the Displays in AffectedDisplays,
	// in ID order. The two lists are sorted independently, so an index in
	// one does not name the same Display in the other. The Fingerprint
	// covers the IDs.
	AffectedDisplayIDs []int `json:"affected_display_ids,omitempty"`
	// selection holds the fingerprint values of the selection, without
	// the impact.
	selection []string
}

// PublishConfirmation is the exact normalized Preview approved by a Producer.
type PublishConfirmation struct {
	DraftRevision     int    `json:"draft_revision"`
	PublishedRevision int    `json:"published_revision"`
	ChangeIDs         []int  `json:"change_ids"`
	Fingerprint       string `json:"fingerprint"`
	// AffectedDisplayIDs are the Display IDs of the confirmed Preview. A
	// Publish whose impact names another Display is stale.
	AffectedDisplayIDs []int `json:"affected_display_ids,omitempty"`
}

// PublishInput contains one confirmed Publish command.
type PublishInput struct {
	EventID      int                 `json:"event_id"`
	CommandID    string              `json:"command_id"`
	Confirmation PublishConfirmation `json:"confirmation"`
	PublishNote  string              `json:"publish_note,omitempty"`
}

// PublishResult is the minimal committed result of Publish.
type PublishResult struct {
	DraftRevision     int   `json:"draft_revision"`
	PublishedRevision int   `json:"published_revision"`
	ChangeIDs         []int `json:"change_ids"`
}

// crewRundownKey identifies one Crew Rundown build exactly. Structural change
// moves a revision; live change moves the stream cursor the Displays already
// resume from.
type crewRundownKey struct {
	draftRevision     int
	publishedRevision int
	streamPosition    uint64
}

// crewRundownCacheEvents bounds how many Events keep a memoized build. Crew
// work concentrates on the live Event and the one being planned next, so a
// small allowance covers real use; an installation that exceeds it starts over
// rather than retaining a projection per Event it has ever served.
const crewRundownCacheEvents = 8

// Queries owns side-effect-free Rundown projections.
type Queries struct {
	storage *store.SQLite
	// streamPosition reports the cursor that advances on every live change
	// visible in the Crew Rundown. A nil streamPosition disables memoization.
	streamPosition func() uint64
	// crewRundowns memoizes one build per Event. Separate Events get separate
	// caches so a Producer planning next year's Event neither evicts nor waits
	// behind the live Event's rebuild.
	crewRundownMutex sync.Mutex
	crewRundowns     map[int]*revisioncache.Cache[crewRundownKey, CrewRundown]
}

// crewRundownCache returns the memo for one Event, creating it on first use.
func (queries *Queries) crewRundownCache(
	eventID int,
) *revisioncache.Cache[crewRundownKey, CrewRundown] {
	queries.crewRundownMutex.Lock()
	defer queries.crewRundownMutex.Unlock()
	if queries.crewRundowns == nil || len(queries.crewRundowns) >= crewRundownCacheEvents {
		queries.crewRundowns = make(
			map[int]*revisioncache.Cache[crewRundownKey, CrewRundown],
			crewRundownCacheEvents,
		)
	}
	found, ok := queries.crewRundowns[eventID]
	if !ok {
		found = &revisioncache.Cache[crewRundownKey, CrewRundown]{}
		queries.crewRundowns[eventID] = found
	}
	return found
}

// NewQueries creates Rundown Queries with explicit persistence.
//
// streamPosition reports the display stream cursor. Crew Rundown builds are
// memoized against it together with the Event's Draft and Published revisions,
// so it must advance whenever live state changes. Pass nil to rebuild the
// projection on every request.
func NewQueries(storage *store.SQLite, streamPosition func() uint64) (*Queries, error) {
	if storage == nil {
		return nil, errors.New("rundown storage is required")
	}
	return &Queries{storage: storage, streamPosition: streamPosition}, nil
}

// PublishPreview forms and fingerprints a dependency-closed effective selection.
func (queries *Queries) PublishPreview(
	ctx context.Context,
	actor auth.Account,
	input PublishPreviewInput,
) (PublishPreview, error) {
	if !canReadEvent(actor, input.EventID) {
		return PublishPreview{}, ErrEventAccessDenied
	}
	// One read transaction gives the selection state and the impact, so
	// that both describe the same Draft and Published Rundown.
	loaded, err := queries.storage.Rundown().LoadPublishPreview(actor.Context(ctx), input.EventID)
	if err != nil {
		return PublishPreview{}, err
	}
	preview, err := formPublishPreview(loaded.State, input.ChangeIDs, true)
	if err != nil {
		return PublishPreview{}, err
	}
	if len(preview.ChangeIDs) == 0 {
		return preview, nil
	}
	if err := addPublishImpact(&preview, loaded.Impact); err != nil {
		return PublishPreview{}, err
	}
	return preview, nil
}

type publishOutcome struct {
	Result    *PublishResult `json:"result,omitempty"`
	Rejection *rejection     `json:"rejection,omitempty"`
}

// Publish atomically creates immutable Published versions for one exact Preview.
func (commands *Commands) Publish(
	ctx context.Context,
	actor auth.Account,
	input PublishInput,
) (PublishResult, error) {
	if err := command.ValidateID(input.CommandID); err != nil {
		return PublishResult{}, &ValidationError{Field: "command_id", Message: err.Error()}
	}
	payload, err := json.Marshal(input)
	if err != nil {
		return PublishResult{}, errors.New("encode Publish command")
	}
	identity := store.CommandIdentity{
		ActorAccountID: actor.ID, CommandID: input.CommandID,
		PayloadHash: command.PayloadHash(string(payload)), Action: "Publish",
		TargetType: "Event", TargetID: strconv.Itoa(input.EventID), Now: commands.now().UTC(),
	}
	ctx = actor.Context(ctx)
	return command.Execute(ctx, command.Plan[PublishResult]{
		Storage: commands.storage, Identity: identity, Replay: decodePublishOutcome,
		Notify: commands.notifyPublishedRundown,
		Authorization: command.Authorization{
			Facts: authz.Event(input.EventID), Refusals: rundownAuthorizationRejections,
		},
		Apply: func(transaction *store.CommandTx) (command.Execution[PublishResult], error) {
			state, loadErr := transaction.Rundown().LoadPublishState(actor.Context(ctx), input.EventID)
			if loadErr != nil {
				return command.Execution[PublishResult]{}, loadErr
			}
			preview, previewErr := formPublishPreview(state, input.Confirmation.ChangeIDs, false)
			if previewErr != nil || len(preview.ValidationFailures) > 0 {
				return publishRejection(rejection{Code: "stale_preview", Message: ErrStalePreview.Error()})
			}
			// A Reinstate or a Display reassignment changes the impact but
			// neither Rundown revision, so the impact is formed again here.
			impact, impactErr := transaction.Rundown().LoadPublishImpact(actor.Context(ctx), input.EventID)
			if impactErr != nil {
				return command.Execution[PublishResult]{}, impactErr
			}
			if addErr := addPublishImpact(&preview, impact); addErr != nil {
				return command.Execution[PublishResult]{}, addErr
			}
			if !confirmationMatches(input.Confirmation, preview) {
				return publishRejection(rejection{Code: "stale_preview", Message: ErrStalePreview.Error()})
			}
			stored, publishErr := transaction.Rundown().Publish(actor.Context(ctx), store.PublishParams{
				EventID:                   input.EventID,
				ExpectedDraftRevision:     input.Confirmation.DraftRevision,
				ExpectedPublishedRevision: input.Confirmation.PublishedRevision,
				ChangeIDs:                 input.Confirmation.ChangeIDs,
				Now:                       identity.Now,
				// The clock is read after BEGIN IMMEDIATE holds the writer.
				WriterAt: commands.now().UTC(),
			})
			if errors.Is(publishErr, store.ErrDraftRevisionConflict) {
				return publishRejection(rejection{Code: "stale_preview", Message: ErrStalePreview.Error()})
			}
			if publishErr != nil {
				return command.Execution[PublishResult]{}, publishErr
			}
			result := PublishResult{
				DraftRevision: stored.DraftRevision, PublishedRevision: stored.PublishedRevision,
				ChangeIDs: stored.ChangeIDs,
			}
			encoded, encodeErr := json.Marshal(publishOutcome{Result: &result})
			if encodeErr != nil {
				return command.Execution[PublishResult]{}, errors.New("encode Publish outcome")
			}
			return command.Success(result, string(encoded)), nil
		},
	})
}

func publishRejection(rejected rejection) (command.Execution[PublishResult], error) {
	encoded, err := json.Marshal(publishOutcome{Rejection: &rejected})
	if err != nil {
		return command.Execution[PublishResult]{}, errors.New("encode rejected Publish outcome")
	}
	return command.RejectEncoded(PublishResult{}, string(encoded), publishRejectionError(rejected)), nil
}

func decodePublishOutcome(encoded string) (PublishResult, error) {
	var outcome publishOutcome
	if err := json.Unmarshal([]byte(encoded), &outcome); err != nil {
		return PublishResult{}, errors.New("decode Publish Command Receipt")
	}
	if outcome.Rejection != nil {
		return PublishResult{}, publishRejectionError(*outcome.Rejection)
	}
	if outcome.Result == nil {
		return PublishResult{}, errors.New("Publish Command Receipt has no outcome")
	}
	return *outcome.Result, nil
}

func publishRejectionError(rejected rejection) error {
	switch rejected.Code {
	case "event_access_denied":
		return ErrEventAccessDenied
	case "stale_preview":
		return ErrStalePreview
	default:
		return errors.New("Publish command was rejected")
	}
}

// formPublishPreview forms the Preview of the requested changes. With
// explain, each Session failure also names the changes that fix it. A
// Publish needs only to know whether the Preview fails, so it does not
// explain.
func formPublishPreview(state store.PublishState, requested []int, explain bool) (PublishPreview, error) {
	preview := PublishPreview{
		DraftRevision: state.DraftRevision, PublishedRevision: state.PublishedRevision,
	}
	reviewAll := len(requested) == 0
	byID := make(map[int]store.PendingDraftChange, len(state.Changes))
	for _, change := range state.Changes {
		byID[change.ID] = change
	}
	requestedSet := make(map[int]struct{}, len(requested))
	if len(requested) == 0 {
		for _, change := range state.Changes {
			if change.Status == "Effective" {
				requested = append(requested, change.ID)
			}
		}
	}
	for _, id := range requested {
		requestedSet[id] = struct{}{}
	}
	selected := make(map[int]struct{}, len(requested))
	var visit func(int) error
	visit = func(id int) error {
		change, exists := byID[id]
		if !exists {
			return ErrPublishSelection
		}
		if change.Status == "Published" {
			return nil
		}
		if change.Status == "Conflicted" {
			return errors.New("draft fact conflicts with a live detail correction and requires review")
		}
		if change.Status != "Effective" {
			return ErrPublishSelection
		}
		if _, exists := selected[id]; exists {
			return nil
		}
		selected[id] = struct{}{}
		for _, dependencyID := range change.Dependencies {
			if err := visit(dependencyID); err != nil {
				return err
			}
		}
		return nil
	}
	validationFailure := ""
	for _, id := range requested {
		if visitErr := visit(id); visitErr != nil {
			validationFailure = visitErr.Error()
			break
		}
	}
	if validationFailure != "" {
		preview.ValidationFailures = []string{validationFailure}
		return preview, nil
	}
	if len(selected) == 0 {
		preview.ValidationFailures = []string{ErrPublishSelection.Error()}
		if reviewAll {
			for _, change := range state.Changes {
				if change.Status == "Conflicted" {
					visible, err := visibleDraftChange(change)
					if err != nil {
						return PublishPreview{}, err
					}
					preview.Changes = append(preview.Changes, visible)
				}
			}
			if len(preview.Changes) != 0 {
				preview.ValidationFailures = []string{"Resolve conflicted Draft facts by editing them before publishing."}
			}
		}
		return preview, nil
	}
	changeIDs := make([]int, 0, len(selected))
	for id := range selected {
		changeIDs = append(changeIDs, id)
	}
	sort.Ints(changeIDs)
	preview.ChangeIDs = changeIDs
	preview.Changes = make([]DraftChange, 0, len(changeIDs))
	affected := make(map[string]struct{})
	fingerprintValues := []string{
		strconv.Itoa(state.DraftRevision), strconv.Itoa(state.PublishedRevision),
	}
	for _, id := range changeIDs {
		change := byID[id]
		if slices.Contains(state.LiveTargetIDs[change.TargetType], change.TargetID) {
			preview.ValidationFailures = []string{"ordinary Publish cannot alter a currently Live Session"}
			return preview, nil
		}
		visible, err := visibleDraftChange(change)
		if err != nil {
			return PublishPreview{}, err
		}
		preview.Changes = append(preview.Changes, visible)
		affected[change.TargetType] = struct{}{}
		if _, explicitlyRequested := requestedSet[id]; !explicitlyRequested {
			preview.AutoIncludedChangeIDs = append(preview.AutoIncludedChangeIDs, id)
		}
		fingerprintValues = append(fingerprintValues, strconv.Itoa(id), change.PayloadJSON)
	}
	if reviewAll {
		for _, change := range state.Changes {
			if change.Status == "Conflicted" {
				visible, err := visibleDraftChange(change)
				if err != nil {
					return PublishPreview{}, err
				}
				preview.Changes = append(preview.Changes, visible)
			}
		}
	}
	for targetType := range affected {
		preview.AffectedStructure = append(preview.AffectedStructure, targetType)
	}
	sort.Strings(preview.AffectedStructure)
	preview.selection = fingerprintValues
	preview.Fingerprint = publishFingerprint(fingerprintValues, nil)
	failures, err := state.SessionFailures(changeIDs, explain)
	if err != nil {
		return PublishPreview{}, err
	}
	preview.ValidationFailures = failures
	return preview, nil
}

func visibleDraftChange(change store.PendingDraftChange) (DraftChange, error) {
	var evidence struct {
		Before json.RawMessage `json:"before"`
		After  json.RawMessage `json:"after"`
	}
	if err := json.Unmarshal([]byte(change.PayloadJSON), &evidence); err != nil {
		return DraftChange{}, fmt.Errorf("decode Draft Change %d evidence: %w", change.ID, err)
	}
	if len(evidence.After) == 0 {
		return DraftChange{}, fmt.Errorf("decode Draft Change %d evidence: missing after value", change.ID)
	}
	return DraftChange{
		ID: change.ID, Kind: change.Kind, TargetType: change.TargetType,
		TargetID: change.TargetID, FactKey: change.FactKey, Status: change.Status,
		PreviousValueJSON: string(evidence.Before),
		CurrentValueJSON:  string(evidence.After),
	}, nil
}

type publishImpactTarget struct {
	ID  int    `json:"ID"`
	Ref string `json:"Ref"`
}

// publishDisplayRoutes collects the routes from a Publish to the Displays
// it changes. They are kept apart from the Lane impact, because a Display
// shows a Session by its explicit Locations, not by the Locations of its
// Lanes.
type publishDisplayRoutes struct {
	// locations holds each Location whose Displays all change: a changed
	// Location, and each Location of a changed Lane, because a Lane-targeted
	// Override resolves to the Location of the Lane.
	locations map[int]struct{}
	// sessionLocations holds each Location where a changed Session is
	// shown, before or after the Publish.
	sessionLocations map[int]struct{}
	// shown gives the Locations where a Published Session is shown now.
	shown map[int][]int
	// session is true when a Session changes, and publicSession when a
	// Session that is Public before or after the Publish changes.
	session, publicSession bool
}

// viewSessions says which changed Sessions reach a Display of a View.
type viewSessions int

const (
	// everySession is a View that shows each Session of the Event.
	everySession viewSessions = iota
	// publicSessions is a View that shows each Public Session of the Event.
	publicSessions
	// locationSessions is a View that shows only the Sessions in the
	// Location of its Display.
	locationSessions
)

// viewSessionScopes follows the Display presentation (internal/displays)
// and the Display Snapshot. A View that is not here counts as one that
// shows each Session, so that the impact does not undercount.
var viewSessionScopes = map[string]viewSessions{
	displayviews.Timeline:      everySession,
	displayviews.EventOverview: publicSessions,
	// Now/Next and the rotating schedule show the Sessions in the Location.
	displayviews.LocationSignage: locationSessions,
	displayviews.CrewOverview:    locationSessions,
	// The Stage Timer shows the Live Session in the Location. A Publish
	// cannot change a Live Session, but the changed Session can go Live
	// later.
	displayviews.StageTimer: locationSessions,
	// The Program Channel is a Session in the Location.
	displayviews.CompetitionOutput: locationSessions,
}

// addSession routes a changed Session. A Display shows the Session in its
// current Display Locations, which a Run Snapshot or a forecast placement
// can set, and after the Publish in its new Locations.
func (routes *publishDisplayRoutes) addSession(session, previous store.PublishedSession, public bool) {
	routes.session = true
	routes.publicSession = routes.publicSession || public
	for _, ids := range [][]int{session.LocationIDs, previous.LocationIDs, routes.shown[session.ID]} {
		for _, id := range ids {
			routes.sessionLocations[id] = struct{}{}
		}
	}
}

func (routes *publishDisplayRoutes) reaches(display store.PublishImpactDisplay) bool {
	if _, ok := routes.locations[display.LocationID]; ok {
		return true
	}
	scope, known := viewSessionScopes[display.ViewKey]
	switch {
	case !known || scope == everySession:
		return routes.session
	case scope == publicSessions:
		return routes.publicSession
	default:
		_, ok := routes.sessionLocations[display.LocationID]
		return ok
	}
}

func addPublishImpact(preview *PublishPreview, impact store.PublishImpactState) error {
	published := impact.Published
	routes := publishDisplayRoutes{
		locations:        make(map[int]struct{}),
		sessionLocations: make(map[int]struct{}),
		shown:            impact.ShownLocationIDs,
	}
	type sessionCreation struct {
		AudienceVisibility string                `json:"AudienceVisibility"`
		Lanes              []publishImpactTarget `json:"Lanes"`
		Locations          []publishImpactTarget `json:"Locations"`
		Tracks             []publishImpactTarget `json:"Tracks"`
	}
	type laneCreation struct {
		Location publishImpactTarget `json:"Location"`
	}
	selected := make(map[int]struct{}, len(preview.ChangeIDs))
	for _, id := range preview.ChangeIDs {
		selected[id] = struct{}{}
	}
	sessions := make(map[int]store.PublishedSession, len(published.Sessions))
	publishedSessionIDs := make(map[int]struct{}, len(published.Sessions))
	for _, session := range published.Sessions {
		sessions[session.ID] = session
		publishedSessionIDs[session.ID] = struct{}{}
	}
	previousSessions := make(map[int]store.PublishedSession)
	// publicSessionIDs holds each Session that a selected change makes
	// Public or that was Public before the change.
	publicSessionIDs := make(map[int]struct{})
	laneIDs := make(map[int]struct{})
	locationIDs := make(map[int]struct{})
	trackIDs := make(map[int]struct{})
	for _, change := range preview.Changes {
		if _, ok := selected[change.ID]; !ok || change.TargetType != "Session" {
			continue
		}
		session, exists := sessions[change.TargetID]
		if !exists {
			var created sessionCreation
			if err := json.Unmarshal([]byte(change.CurrentValueJSON), &created); err != nil {
				return fmt.Errorf("decode Session %d Publish impact: %w", change.TargetID, err)
			}
			session = store.PublishedSession{
				ID: change.TargetID, LaneIDs: draftTargetIDs(created.Lanes),
				LocationIDs:        draftTargetIDs(created.Locations),
				TrackIDs:           draftTargetIDs(created.Tracks),
				AudienceVisibility: created.AudienceVisibility,
			}
			// A creation without a visibility counts as Public, so that
			// the impact does not undercount the Event Overview.
			if session.AudienceVisibility == "" {
				session.AudienceVisibility = string(AudiencePublic)
			}
			sessions[session.ID] = session
		}
		_, wasPublished := publishedSessionIDs[session.ID]
		if _, captured := previousSessions[session.ID]; wasPublished && !captured {
			previous := session
			previous.LaneIDs = slices.Clone(session.LaneIDs)
			previous.LocationIDs = slices.Clone(session.LocationIDs)
			previous.TrackIDs = slices.Clone(session.TrackIDs)
			previousSessions[session.ID] = previous
		}
		if change.FactKey == "audience_visibility" {
			public, err := touchesPublic(change)
			if err != nil {
				return err
			}
			if public {
				publicSessionIDs[session.ID] = struct{}{}
			}
		}
		family, encodedID, membership := strings.Cut(change.FactKey, ":")
		list := sessionMembers(&session, family)
		if list == nil {
			continue
		}
		// The writers apply the changes of a Session in Draft revision
		// order, not in this order. A legacy change replaces the whole
		// list, so the final list here can differ from the Published one.
		// Each member that a change adds is therefore affected. The
		// Preview counts every membership that a selected change touches,
		// so it can name a member that the final list does not keep.
		added := map[string]map[int]struct{}{"lanes": laneIDs, "locations": locationIDs}[family]
		if !membership {
			var ids []int
			if err := json.Unmarshal([]byte(change.CurrentValueJSON), &ids); err != nil {
				return fmt.Errorf("decode Draft list %q value: %w", change.FactKey, err)
			}
			*list = ids
			sessions[session.ID] = session
			for _, id := range ids {
				if added != nil {
					added[id] = struct{}{}
				}
				if family == "locations" {
					routes.sessionLocations[id] = struct{}{}
				}
			}
			continue
		}
		id, err := strconv.Atoi(encodedID)
		if err != nil {
			return fmt.Errorf("decode Draft membership %q: %w", change.FactKey, err)
		}
		var present bool
		if err := json.Unmarshal([]byte(change.CurrentValueJSON), &present); err != nil {
			return fmt.Errorf("decode Draft membership %q value: %w", change.FactKey, err)
		}
		if present && added != nil {
			added[id] = struct{}{}
		}
		if present && family == "locations" {
			routes.sessionLocations[id] = struct{}{}
		}
		*list = setMembership(*list, id, present)
		sessions[session.ID] = session
	}
	laneLocations := make(map[int]int, len(published.Lanes))
	publishedLaneLocations := make(map[int]int, len(published.Lanes))
	for _, lane := range published.Lanes {
		laneLocations[lane.ID] = lane.LocationID
		publishedLaneLocations[lane.ID] = lane.LocationID
	}
	// A Draft Lane joins only through its selected creation: a Lane that
	// the Publish does not create stays out of the impact.
	for _, change := range preview.Changes {
		if _, ok := selected[change.ID]; !ok || change.TargetType != "Lane" {
			continue
		}
		if change.FactKey == "entity" {
			var created laneCreation
			if err := json.Unmarshal([]byte(change.CurrentValueJSON), &created); err != nil {
				return fmt.Errorf("decode Lane %d Publish impact: %w", change.TargetID, err)
			}
			laneLocations[change.TargetID] = created.Location.ID
		}
		if change.FactKey == "location" {
			var locationID int
			if err := json.Unmarshal([]byte(change.CurrentValueJSON), &locationID); err != nil {
				return fmt.Errorf("decode Lane %d Location impact: %w", change.TargetID, err)
			}
			laneLocations[change.TargetID] = locationID
		}
	}
	for _, change := range preview.Changes {
		if _, ok := selected[change.ID]; !ok {
			continue
		}
		switch change.TargetType {
		case "Lane":
			laneIDs[change.TargetID] = struct{}{}
			routes.locations[laneLocations[change.TargetID]] = struct{}{}
			if change.FactKey == "location" {
				var previousLocationID int
				if err := json.Unmarshal(
					[]byte(change.PreviousValueJSON),
					&previousLocationID,
				); err != nil {
					return fmt.Errorf("decode Lane %d previous Location impact: %w", change.TargetID, err)
				}
				locationIDs[previousLocationID] = struct{}{}
				routes.locations[previousLocationID] = struct{}{}
				// A second move supersedes the first, so the previous value
				// can be a Draft Location. The Lane leaves its Published
				// Location too.
				if publishedLocationID, ok := publishedLaneLocations[change.TargetID]; ok {
					locationIDs[publishedLocationID] = struct{}{}
					routes.locations[publishedLocationID] = struct{}{}
				}
			}
		case "Location":
			locationIDs[change.TargetID] = struct{}{}
			routes.locations[change.TargetID] = struct{}{}
		case "Track":
			trackIDs[change.TargetID] = struct{}{}
		case "Session":
			session := sessions[change.TargetID]
			for _, id := range session.LaneIDs {
				laneIDs[id] = struct{}{}
			}
			for _, id := range session.LocationIDs {
				locationIDs[id] = struct{}{}
			}
			previous := previousSessions[change.TargetID]
			for _, id := range previous.LaneIDs {
				laneIDs[id] = struct{}{}
			}
			for _, id := range previous.LocationIDs {
				locationIDs[id] = struct{}{}
			}
			routes.addSession(session, previous, isPublicSession(session, publicSessionIDs))
		}
	}
	// No View shows a Track. A Track change counts as a change of each
	// Session in the Track, so it can name a Display that does not change.
	for _, session := range sessions {
		if !intersects(session.TrackIDs, trackIDs) {
			continue
		}
		for _, id := range session.LaneIDs {
			laneIDs[id] = struct{}{}
		}
		for _, id := range session.LocationIDs {
			locationIDs[id] = struct{}{}
		}
		routes.addSession(session, previousSessions[session.ID], isPublicSession(session, publicSessionIDs))
	}
	// A Location can hold more than one Lane. Find each affected Location
	// first, so that each Lane in an affected Location is affected, in any
	// Lane order. The Lanes are visited in ID order, so that a test can
	// give both orders.
	laneOrder := slices.Sorted(maps.Keys(laneLocations))
	for _, laneID := range laneOrder {
		if _, selectedLane := laneIDs[laneID]; selectedLane {
			locationIDs[laneLocations[laneID]] = struct{}{}
		}
	}
	for _, laneID := range laneOrder {
		locationID := laneLocations[laneID]
		_, selectedLane := laneIDs[laneID]
		_, selectedLocation := locationIDs[locationID]
		if selectedLane || selectedLocation {
			preview.AffectedLanes = append(preview.AffectedLanes, identityLabel("Lane", laneID, ""))
		}
	}
	for _, display := range impact.Displays {
		if routes.reaches(display) {
			preview.AffectedDisplays = append(
				preview.AffectedDisplays,
				identityLabel("Display", display.ID, display.Name),
			)
			preview.AffectedDisplayIDs = append(preview.AffectedDisplayIDs, display.ID)
		}
	}
	sort.Strings(preview.AffectedLanes)
	sort.Strings(preview.AffectedDisplays)
	slices.Sort(preview.AffectedDisplayIDs)
	preview.AffectedDisplayIDs = slices.Compact(preview.AffectedDisplayIDs)
	preview.Fingerprint = publishFingerprint(preview.selection, preview.AffectedDisplayIDs)
	return nil
}

// publishFingerprint binds a selection and the Display IDs of its impact.
// The marker keeps each fingerprint apart from one that a Preview made
// before the Fingerprint covered the Displays, so a confirmation that
// holds such a fingerprint is stale.
func publishFingerprint(selection []string, displayIDs []int) string {
	values := make([]string, 0, len(selection)+1+len(displayIDs))
	values = append(values, selection...)
	values = append(values, "affected_display_ids")
	for _, id := range displayIDs {
		values = append(values, strconv.Itoa(id))
	}
	return command.PayloadHash(values...)
}

// isPublicSession reports whether a Session is Public before or after the
// Publish. The visibility of a Session in the impact is its Published one,
// or the one of its creation.
func isPublicSession(session store.PublishedSession, publicSessionIDs map[int]struct{}) bool {
	_, changedPublic := publicSessionIDs[session.ID]
	return changedPublic || session.AudienceVisibility == string(AudiencePublic)
}

// touchesPublic reports whether a visibility change has Public as its
// previous or its new value. The previous value can be a Draft value that
// the change supersedes.
func touchesPublic(change DraftChange) (bool, error) {
	for _, encoded := range []string{change.PreviousValueJSON, change.CurrentValueJSON} {
		if encoded == "" {
			continue
		}
		var visibility string
		if err := json.Unmarshal([]byte(encoded), &visibility); err != nil {
			return false, fmt.Errorf("decode Session %d visibility impact: %w", change.TargetID, err)
		}
		if visibility == string(AudiencePublic) {
			return true, nil
		}
	}
	return false, nil
}

func intersects(ids []int, selected map[int]struct{}) bool {
	for _, id := range ids {
		if _, ok := selected[id]; ok {
			return true
		}
	}
	return false
}

func identityLabel(kind string, id int, name string) string {
	label := kind + " #" + strconv.Itoa(id)
	if name != "" {
		label += " " + name
	}
	return label
}

// sessionMembers returns the member list of the Session for a membership
// family, or nil for another fact.
func sessionMembers(session *store.PublishedSession, family string) *[]int {
	switch family {
	case "lanes":
		return &session.LaneIDs
	case "locations":
		return &session.LocationIDs
	case "tracks":
		return &session.TrackIDs
	default:
		return nil
	}
}

func setMembership(ids []int, id int, present bool) []int {
	index := slices.Index(ids, id)
	if present && index < 0 {
		return append(ids, id)
	}
	if !present && index >= 0 {
		return slices.Delete(ids, index, index+1)
	}
	return ids
}

func draftTargetIDs(targets []publishImpactTarget) []int {
	ids := make([]int, 0, len(targets))
	for _, target := range targets {
		ids = append(ids, target.ID)
	}
	return ids
}

// confirmationMatches reports whether a confirmation still holds for a
// Preview formed in the Publish transaction. The fingerprint binds the
// confirmed Display IDs to the confirmed selection. The Preview can name
// fewer Displays than the confirmation, but not another Display, so that
// a Publish never changes a Display that the Producer did not confirm.
func confirmationMatches(confirmation PublishConfirmation, preview PublishPreview) bool {
	confirmed := slices.Compact(slices.Sorted(slices.Values(confirmation.AffectedDisplayIDs)))
	return confirmation.DraftRevision == preview.DraftRevision &&
		confirmation.PublishedRevision == preview.PublishedRevision &&
		slices.Equal(confirmation.ChangeIDs, preview.ChangeIDs) &&
		confirmation.Fingerprint == publishFingerprint(preview.selection, confirmed) &&
		containsEach(confirmed, preview.AffectedDisplayIDs)
}

// containsEach reports whether the sorted IDs hold each of the wanted IDs.
func containsEach(sorted, wanted []int) bool {
	for _, id := range wanted {
		if _, found := slices.BinarySearch(sorted, id); !found {
			return false
		}
	}
	return true
}

func canReadEvent(actor auth.Account, eventID int) bool {
	return authz.Holds(actor.Identity(), eventID, authz.ViewEventCrew)
}

// CrewRundown is the current Published structural projection for authorized crew.
type CrewRundown struct {
	DraftRevision     int            `json:"draft_revision"`
	PublishedRevision int            `json:"published_revision"`
	Locations         []CrewLocation `json:"locations"`
	Lanes             []CrewLane     `json:"lanes"`
	Tracks            []CrewTrack    `json:"tracks"`
	Sessions          []CrewSession  `json:"sessions"`
}

// DraftRundown is the current materialized editable structural projection.
type DraftRundown CrewRundown

// CrewLocation is one current Published Location.
type CrewLocation struct {
	ID   int    `json:"id"`
	Name string `json:"name"`
}

// CrewLane is one current Published Lane.
type CrewLane struct {
	ID         int    `json:"id"`
	Name       string `json:"name"`
	LocationID int    `json:"location_id"`
}

// CrewTrack is one current Published Track.
type CrewTrack struct {
	ID   int    `json:"id"`
	Name string `json:"name"`
}

// CrewSession is one current Published Session with crew-only detail.
type CrewSession struct {
	ID                 int                `json:"id"`
	Title              string             `json:"title"`
	Speaker            string             `json:"speaker,omitempty"`
	Type               SessionType        `json:"type"`
	AudienceVisibility AudienceVisibility `json:"audience_visibility"`
	PublicDetails      string             `json:"public_details,omitempty"`
	CrewNotes          string             `json:"crew_notes,omitempty"`
	PlannedStart       time.Time          `json:"planned_start"`
	PlannedEnd         time.Time          `json:"planned_end"`
	TimingPolicy       TimingPolicy       `json:"timing_policy"`
	MinimumDuration    time.Duration      `json:"minimum_duration"`
	StartBoundary      Boundary           `json:"start_boundary"`
	EndBoundary        Boundary           `json:"end_boundary"`
	UploadDeadline     time.Time          `json:"upload_deadline,omitzero"`
	SubmissionDeadline time.Time          `json:"submission_deadline,omitzero"`
	EntryDefault       EntryDisposition   `json:"entry_default_disposition,omitempty"`
	LaneIDs            []int              `json:"lane_ids"`
	LocationIDs        []int              `json:"location_ids"`
	TrackIDs           []int              `json:"track_ids"`
	Lifecycle          SessionLifecycle   `json:"lifecycle"`
	LiveStateRevision  int                `json:"live_state_revision"`
	ForecastStart      time.Time          `json:"forecast_start"`
	ForecastEnd        time.Time          `json:"forecast_end"`
}

// CrewRundown returns current Published structure only through a purpose-built projection.
func (queries *Queries) CrewRundown(
	ctx context.Context,
	actor auth.Account,
	eventID int,
) (CrewRundown, error) {
	if !canReadEvent(actor, eventID) {
		return CrewRundown{}, ErrEventAccessDenied
	}
	scoped := actor.Context(ctx)
	if queries.streamPosition == nil {
		return queries.buildCrewRundown(scoped, eventID)
	}
	revisions, err := queries.storage.Rundown().LoadRundownRevisions(scoped, eventID)
	if err != nil {
		return CrewRundown{}, err
	}
	key := crewRundownKey{
		draftRevision:     revisions.DraftRevision,
		publishedRevision: revisions.PublishedRevision,
		streamPosition:    queries.streamPosition(),
	}
	cache := queries.crewRundownCache(eventID)
	return cache.Load(scoped, key, func(ctx context.Context) (CrewRundown, error) {
		return queries.buildCrewRundown(ctx, eventID)
	})
}

// buildCrewRundown loads and projects the whole Published structure.
func (queries *Queries) buildCrewRundown(ctx context.Context, eventID int) (CrewRundown, error) {
	stored, err := queries.storage.LoadCrewRundown(ctx, eventID)
	if err != nil {
		return CrewRundown{}, err
	}
	return projectRundown(
		stored.DraftRevision,
		stored.PublishedRevision,
		stored.Locations,
		stored.Lanes,
		stored.Tracks,
		stored.Sessions,
	), nil
}

// DisplayLocations returns the narrow Published Location projection needed for Display routing.
func (queries *Queries) DisplayLocations(
	ctx context.Context,
	actor auth.Account,
	eventID int,
) ([]CrewLocation, error) {
	if !authz.Holds(actor.Identity(), 0, authz.AdministerDisplays) {
		return nil, ErrEventAccessDenied
	}
	stored, err := queries.storage.Rundown().LoadDisplayLocations(actor.Context(ctx), eventID)
	if err != nil {
		return nil, err
	}
	result := make([]CrewLocation, 0, len(stored))
	for _, location := range stored {
		result = append(result, CrewLocation{ID: location.ID, Name: location.Name})
	}
	return result, nil
}

// AdministrationLanes returns Published Lanes for the Administrator Event
// Grant Lane picker, independent of whether the Administrator also holds an
// Event Grant on eventID: an Administrator routinely grants Lane-scoped
// access to Events they do not themselves work.
func (queries *Queries) AdministrationLanes(
	ctx context.Context,
	actor auth.Account,
	eventID int,
) ([]CrewLane, error) {
	if !authz.Holds(actor.Identity(), 0, authz.AdministerEvents) {
		return nil, ErrEventAccessDenied
	}
	stored, err := queries.storage.Rundown().LoadAdministrationLanes(actor.Context(ctx), eventID)
	if err != nil {
		return nil, err
	}
	result := make([]CrewLane, 0, len(stored))
	for _, lane := range stored {
		result = append(result, CrewLane{ID: lane.ID, Name: lane.Name, LocationID: lane.LocationID})
	}
	return result, nil
}

// DraftRundown returns current materialized Draft state for an authorized Producer.
func (queries *Queries) DraftRundown(
	ctx context.Context,
	actor auth.Account,
	eventID int,
) (DraftRundown, error) {
	if !authz.Holds(actor.Identity(), eventID, authz.ConfigureRundown) {
		return DraftRundown{}, ErrEventAccessDenied
	}
	stored, err := queries.storage.Rundown().LoadDraftRundown(actor.Context(ctx), eventID)
	if err != nil {
		return DraftRundown{}, err
	}
	return DraftRundown(projectRundown(
		stored.DraftRevision,
		stored.PublishedRevision,
		stored.Locations,
		stored.Lanes,
		stored.Tracks,
		stored.Sessions,
	)), nil
}

func projectRundown(
	draftRevision, publishedRevision int,
	locations []store.PublishedLocation,
	lanes []store.PublishedLane,
	tracks []store.PublishedTrack,
	sessions []store.PublishedSession,
) CrewRundown {
	result := CrewRundown{
		DraftRevision: draftRevision, PublishedRevision: publishedRevision,
		Locations: make([]CrewLocation, 0, len(locations)),
		Lanes:     make([]CrewLane, 0, len(lanes)),
		Tracks:    make([]CrewTrack, 0, len(tracks)),
		Sessions:  make([]CrewSession, 0, len(sessions)),
	}
	for _, item := range locations {
		result.Locations = append(result.Locations, CrewLocation{ID: item.ID, Name: item.Name})
	}
	for _, item := range lanes {
		result.Lanes = append(result.Lanes, CrewLane{ID: item.ID, Name: item.Name, LocationID: item.LocationID})
	}
	for _, item := range tracks {
		result.Tracks = append(result.Tracks, CrewTrack{ID: item.ID, Name: item.Name})
	}
	for _, item := range sessions {
		result.Sessions = append(result.Sessions, CrewSession{
			ID: item.ID, Title: item.Title, Speaker: item.Speaker, Type: SessionType(item.Type),
			AudienceVisibility: AudienceVisibility(item.AudienceVisibility),
			PublicDetails:      item.PublicDetails, CrewNotes: item.CrewNotes,
			PlannedStart: item.PlannedStart, PlannedEnd: item.PlannedEnd,
			TimingPolicy:    TimingPolicy(item.TimingPolicy),
			MinimumDuration: time.Duration(item.MinimumDurationSeconds) * time.Second,
			StartBoundary:   Boundary(item.StartBoundary), EndBoundary: Boundary(item.EndBoundary),
			UploadDeadline: item.UploadDeadline, SubmissionDeadline: item.SubmissionDeadline,
			EntryDefault: EntryDisposition(item.EntryDefaultDisposition),
			LaneIDs:      item.LaneIDs, LocationIDs: item.LocationIDs, TrackIDs: item.TrackIDs,
			Lifecycle: SessionLifecycle(item.Lifecycle), LiveStateRevision: item.LiveStateRevision,
			ForecastStart: item.ForecastStart, ForecastEnd: item.ForecastEnd,
		})
	}
	return result
}
