// Package rundown stages and publishes Event structure through deep command and query APIs.
package rundown

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/dotwaffle/beamers/internal/auth"
	"github.com/dotwaffle/beamers/internal/authz"
	"github.com/dotwaffle/beamers/internal/command"
	"github.com/dotwaffle/beamers/internal/sessionrules"
	"github.com/dotwaffle/beamers/internal/store"
)

var (
	// ErrEventAccessDenied means the actor cannot produce the Event Rundown.
	ErrEventAccessDenied = errors.New("event access denied")
	// ErrCommandConflict means a Command ID was reused for different work.
	ErrCommandConflict = store.ErrCommandConflict
	// ErrDraftRevisionConflict means the proposed Draft base is no longer valid.
	ErrDraftRevisionConflict = store.ErrDraftRevisionConflict
	// ErrDraftChangeIrreversible means a Draft change has no prior value to restore.
	ErrDraftChangeIrreversible = store.ErrDraftChangeIrreversible
)

// rundownAuthorizationRejections maps the Capability Table's refusal back
// to this package's sentinel, so an evaluated refusal returns the error the
// imperative check returns.
var rundownAuthorizationRejections = command.RejectionTable{
	Rejections: []command.Rejection{{Err: ErrEventAccessDenied, Code: "event_access_denied"}},
}

// DraftRevisionConflictError describes current overlapping facts for a stale edit.
type DraftRevisionConflictError = store.DraftRevisionConflictError

// ValidationError describes one actionable invalid Draft field. A
// refusal by a Session rule also names the Session, the rule and the
// Draft facts that the rule reads.
type ValidationError struct {
	Field   string
	Message string
	// SessionID names an existing Session, and SessionRef a Session that
	// the edit creates.
	SessionID  int
	SessionRef string
	Rule       string
	Facts      []string
}

// Error implements error.
func (err *ValidationError) Error() string {
	return err.Field + ": " + err.Message
}

// TargetRef identifies an existing stable identity or a creation in the same Draft Edit.
type TargetRef struct {
	ID  int    `json:"id,omitempty"`
	Ref string `json:"ref,omitempty"`
}

// LocationDraftInput creates one Location in shared Draft state.
type LocationDraftInput struct {
	ID           int      `json:"id,omitempty"`
	Ref          string   `json:"ref"`
	Name         string   `json:"name"`
	UpdateFields []string `json:"update_fields,omitempty"`
}

// LaneDraftInput creates one Lane in shared Draft state.
type LaneDraftInput struct {
	ID           int       `json:"id,omitempty"`
	Ref          string    `json:"ref"`
	Name         string    `json:"name"`
	Location     TargetRef `json:"location"`
	UpdateFields []string  `json:"update_fields,omitempty"`
}

// TrackDraftInput creates one Track in shared Draft state.
type TrackDraftInput struct {
	ID           int      `json:"id,omitempty"`
	Ref          string   `json:"ref"`
	Name         string   `json:"name"`
	UpdateFields []string `json:"update_fields,omitempty"`
}

// SessionType is one supported version-one Session type.
type SessionType string

const (
	// SessionPresentation is a talk or other presented content.
	SessionPresentation SessionType = "Presentation"
	// SessionCompetition is a judged or scored activity.
	SessionCompetition SessionType = "Competition"
	// SessionBreak is a planned pause in programmed content.
	SessionBreak SessionType = "Break"
	// SessionActivity is participatory programmed content.
	SessionActivity SessionType = "Activity"
	// SessionCeremony is formal programmed content.
	SessionCeremony SessionType = "Ceremony"
	// SessionPerformance is staged entertainment.
	SessionPerformance SessionType = "Performance"
	// SessionHold reserves time without committed content.
	SessionHold SessionType = "Hold"
)

// SessionLifecycle is one live progression state for a Published Session.
type SessionLifecycle string

const (
	// SessionScheduled has not started.
	SessionScheduled SessionLifecycle = "Scheduled"
	// SessionLive is currently running.
	SessionLive SessionLifecycle = "Live"
	// SessionEnded completed normally.
	SessionEnded SessionLifecycle = "Ended"
	// SessionCanceled was canceled before normal completion.
	SessionCanceled SessionLifecycle = "Canceled"
)

// AudienceVisibility controls whether a Published Session reaches public projections.
type AudienceVisibility string

const (
	// AudiencePublic permits the Session to appear in public projections.
	AudiencePublic AudienceVisibility = "Public"
	// AudienceCrewOnly confines the Session to crew projections.
	AudienceCrewOnly AudienceVisibility = "CrewOnly"
)

// TimingPolicy determines a live Session's target behavior.
type TimingPolicy string

const (
	// TimingFixedEnd preserves the planned end when live timing changes.
	TimingFixedEnd TimingPolicy = "FixedEnd"
	// TimingFixedDuration preserves the planned duration when live timing changes.
	TimingFixedDuration TimingPolicy = "FixedDuration"
	// TimingManualEnd requires an operator to end the Session.
	TimingManualEnd TimingPolicy = "ManualEnd"
)

// Boundary controls whether automatic timing changes may move one Session edge.
type Boundary string

const (
	// BoundaryHard prevents automatic timing changes from moving an edge.
	BoundaryHard Boundary = "Hard"
	// BoundarySoft permits automatic timing changes to move an edge.
	BoundarySoft Boundary = "Soft"
)

// EntryDisposition controls whether a Competition Entry participates.
type EntryDisposition string

const (
	// EntryPending keeps a new Entry crew-only and nonparticipating.
	EntryPending EntryDisposition = "Pending"
	// EntryIncluded makes a new Entry public and participating.
	EntryIncluded EntryDisposition = "Included"
	// EntryRejected retains an Entry without participation.
	EntryRejected EntryDisposition = "Rejected"
)

// SessionDraftInput creates one Session in shared Draft state.
type SessionDraftInput struct {
	ID                 int                `json:"id,omitempty"`
	Ref                string             `json:"ref"`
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
	Lanes              []TargetRef        `json:"lanes"`
	Locations          []TargetRef        `json:"locations"`
	Tracks             []TargetRef        `json:"tracks,omitempty"`
	AddLanes           []TargetRef        `json:"add_lanes,omitempty"`
	RemoveLanes        []TargetRef        `json:"remove_lanes,omitempty"`
	AddLocations       []TargetRef        `json:"add_locations,omitempty"`
	RemoveLocations    []TargetRef        `json:"remove_locations,omitempty"`
	AddTracks          []TargetRef        `json:"add_tracks,omitempty"`
	RemoveTracks       []TargetRef        `json:"remove_tracks,omitempty"`
	UpdateFields       []string           `json:"update_fields,omitempty"`
}

// EditDraftInput is one atomic set of structural creations.
type EditDraftInput struct {
	EventID               int                  `json:"event_id"`
	CommandID             string               `json:"command_id"`
	ExpectedDraftRevision int                  `json:"expected_draft_revision"`
	Locations             []LocationDraftInput `json:"locations,omitempty"`
	Lanes                 []LaneDraftInput     `json:"lanes,omitempty"`
	Tracks                []TrackDraftInput    `json:"tracks,omitempty"`
	Sessions              []SessionDraftInput  `json:"sessions,omitempty"`
}

// DraftChange identifies one independently publishable effective change.
type DraftChange struct {
	ID                int    `json:"id"`
	Kind              string `json:"kind"`
	TargetType        string `json:"target_type"`
	TargetID          int    `json:"target_id"`
	FactKey           string `json:"fact_key,omitempty"`
	Status            string `json:"status,omitempty"`
	PreviousValueJSON string `json:"previous_value_json,omitempty"`
	CurrentValueJSON  string `json:"current_value_json,omitempty"`
}

// EditDraftResult is the minimal committed result of one Draft Edit.
type EditDraftResult struct {
	DraftRevision int           `json:"draft_revision"`
	Changes       []DraftChange `json:"changes"`
}

// Commands owns Rundown state transitions and their durable evidence.
type Commands struct {
	storage        *store.SQLite
	now            func() time.Time
	notifyDisplays func()
	notifySchedule func()
}

// NewCommands creates Rundown Commands with explicit persistence and clock dependencies.
func NewCommands(
	storage *store.SQLite,
	now func() time.Time,
	notifyDisplays func(),
	notifySchedule func(),
) (*Commands, error) {
	if storage == nil {
		return nil, errors.New("rundown storage is required")
	}
	if now == nil {
		return nil, errors.New("rundown clock is required")
	}
	return &Commands{
		storage: storage, now: now,
		notifyDisplays: notifyDisplays, notifySchedule: notifySchedule,
	}, nil
}

func (commands *Commands) notifyPublishedRundown() {
	if commands.notifyDisplays != nil {
		commands.notifyDisplays()
	}
	if commands.notifySchedule != nil {
		commands.notifySchedule()
	}
}

type editDraftOutcome struct {
	Result    *EditDraftResult `json:"result,omitempty"`
	Rejection *rejection       `json:"rejection,omitempty"`
}

type rejection struct {
	Code                 string        `json:"code"`
	Field                string        `json:"field,omitempty"`
	Message              string        `json:"message,omitempty"`
	SessionID            int           `json:"session_id,omitempty"`
	SessionRef           string        `json:"session_ref,omitempty"`
	Rule                 string        `json:"rule,omitempty"`
	Facts                []string      `json:"facts,omitempty"`
	CurrentDraftRevision int           `json:"current_draft_revision,omitempty"`
	OverlappingChanges   []DraftChange `json:"overlapping_changes,omitempty"`
}

// EditDraft validates and atomically records one set of structural creations.
func (commands *Commands) EditDraft(
	ctx context.Context,
	actor auth.Account,
	input EditDraftInput,
) (EditDraftResult, error) {
	if err := command.ValidateID(input.CommandID); err != nil {
		return EditDraftResult{}, &ValidationError{Field: "command_id", Message: err.Error()}
	}
	payload, err := json.Marshal(input)
	if err != nil {
		return EditDraftResult{}, errors.New("encode Edit Draft command")
	}
	identity := store.CommandIdentity{
		ActorAccountID: actor.ID,
		CommandID:      input.CommandID,
		PayloadHash:    command.PayloadHash(string(payload)),
		Action:         "EditDraft",
		TargetType:     "Event",
		TargetID:       strconv.Itoa(input.EventID),
		Now:            commands.now().UTC(),
	}
	ctx = actor.Context(ctx)
	return command.Execute(ctx, command.Plan[EditDraftResult]{
		Storage: commands.storage, Identity: identity, Replay: decodeEditDraftOutcome,
		Authorization: command.Authorization{
			Facts: authz.Event(input.EventID), Refusals: rundownAuthorizationRejections,
		},
		Apply: func(transaction *store.CommandTx) (command.Execution[EditDraftResult], error) {
			normalized, validationErr := ValidateEditDraft(input)
			if validationErr != nil {
				return editDraftRejection(validationRejection(validationErr))
			}
			stored, editErr := transaction.EditDraft(actor.Context(ctx), EditDraftParams(actor.ID, normalized, identity.Now))
			if ruleErr, broken := errors.AsType[*store.SessionRuleError](editErr); broken {
				return editDraftRejection(sessionRuleRejection(ruleErr, ""))
			}
			if errors.Is(editErr, store.ErrDraftReference) {
				return editDraftRejection(draftReferenceRejection)
			}
			if errors.Is(editErr, ErrDraftRevisionConflict) {
				var conflict *store.DraftRevisionConflictError
				_ = errors.As(editErr, &conflict)
				rejected := rejection{Code: "draft_revision_conflict", Message: ErrDraftRevisionConflict.Error()}
				if conflict != nil {
					rejected.CurrentDraftRevision = conflict.CurrentDraftRevision
					rejected.OverlappingChanges = editDraftResult(store.EditDraftResult{Changes: conflict.OverlappingChanges}).Changes
				}
				return editDraftRejection(rejected)
			}
			if editErr != nil {
				return command.Execution[EditDraftResult]{}, editErr
			}
			result := editDraftResult(stored)
			encoded, encodeErr := json.Marshal(editDraftOutcome{Result: &result})
			if encodeErr != nil {
				return command.Execution[EditDraftResult]{}, errors.New("encode Edit Draft outcome")
			}
			return command.Success(result, string(encoded)), nil
		},
	})
}

// draftReferenceRejection is the refusal of a Draft that references
// unknown structure or that the Session type does not allow.
var draftReferenceRejection = rejection{
	Code: "validation", Field: "references", Message: "must identify Draft structure in this Event",
}

// sessionRuleRejection is the validation refusal of a Session that breaks
// a Session rule. It names the first violation, its field and the
// Session. The advice follows the rule message, for a caller that cannot
// change the facts that the rule reads.
func sessionRuleRejection(ruleErr *store.SessionRuleError, advice string) rejection {
	rejected := rejection{
		Code: "validation", Field: "sessions", Message: "must satisfy the Session rules",
		SessionID: ruleErr.SessionID, SessionRef: ruleErr.SessionRef,
	}
	if len(ruleErr.Violations) > 0 {
		first := ruleErr.Violations[0]
		rejected.Field, rejected.Message = ViolationField(first), first.Message
		rejected.Rule, rejected.Facts = first.Rule, first.Facts
	}
	if advice != "" {
		rejected.Message += "; " + advice
	}
	return rejected
}

// validationRejection is the recorded refusal of an input that
// ValidateEditDraft refuses. It keeps the Session, the rule and the facts
// that the error names.
func validationRejection(err error) rejection {
	rejected := rejection{Code: "validation", Field: "draft", Message: err.Error()}
	if invalid, named := errors.AsType[*ValidationError](err); named {
		rejected.Field, rejected.Message = invalid.Field, invalid.Message
		rejected.SessionID, rejected.SessionRef = invalid.SessionID, invalid.SessionRef
		rejected.Rule, rejected.Facts = invalid.Rule, invalid.Facts
	}
	return rejected
}

func editDraftRejection(rejected rejection) (command.Execution[EditDraftResult], error) {
	encoded, err := json.Marshal(editDraftOutcome{Rejection: &rejected})
	if err != nil {
		return command.Execution[EditDraftResult]{}, errors.New("encode rejected Edit Draft outcome")
	}
	return command.RejectEncoded(EditDraftResult{}, string(encoded), rejectionError(rejected)), nil
}

func decodeEditDraftOutcome(encoded string) (EditDraftResult, error) {
	var outcome editDraftOutcome
	if err := json.Unmarshal([]byte(encoded), &outcome); err != nil {
		return EditDraftResult{}, errors.New("decode Edit Draft Command Receipt")
	}
	if outcome.Rejection != nil {
		return EditDraftResult{}, rejectionError(*outcome.Rejection)
	}
	if outcome.Result == nil {
		return EditDraftResult{}, errors.New("edit Draft Command Receipt has no outcome")
	}
	return *outcome.Result, nil
}

func rejectionError(rejected rejection) error {
	switch rejected.Code {
	case "event_access_denied":
		return ErrEventAccessDenied
	case "draft_revision_conflict":
		if rejected.CurrentDraftRevision > 0 || len(rejected.OverlappingChanges) > 0 {
			changes := make([]store.DraftChangeResult, 0, len(rejected.OverlappingChanges))
			for _, change := range rejected.OverlappingChanges {
				changes = append(changes, store.DraftChangeResult{
					ID: change.ID, Kind: change.Kind, TargetType: change.TargetType, TargetID: change.TargetID,
					FactKey: change.FactKey, Status: change.Status,
					CurrentValueJSON: change.CurrentValueJSON,
				})
			}
			return &store.DraftRevisionConflictError{CurrentDraftRevision: rejected.CurrentDraftRevision, OverlappingChanges: changes}
		}
		return ErrDraftRevisionConflict
	case "validation":
		return &ValidationError{
			Field: rejected.Field, Message: rejected.Message,
			SessionID: rejected.SessionID, SessionRef: rejected.SessionRef,
			Rule: rejected.Rule, Facts: rejected.Facts,
		}
	default:
		return errors.New("edit Draft command was rejected")
	}
}

// ValidateEditDraft normalizes and validates one complete Draft Edit.
func ValidateEditDraft(input EditDraftInput) (EditDraftInput, error) {
	if input.EventID <= 0 {
		return EditDraftInput{}, invalid("event_id", "must identify an Event")
	}
	if input.ExpectedDraftRevision < 0 {
		return EditDraftInput{}, invalid("expected_draft_revision", "must not be negative")
	}
	if len(input.Locations)+len(input.Lanes)+len(input.Tracks)+len(input.Sessions) == 0 {
		return EditDraftInput{}, invalid("changes", "must contain at least one structural change")
	}
	locationRefs, err := validateNamedRefs("locations", input.Locations, func(item LocationDraftInput) (int, string, string, []string) {
		return item.ID, item.Ref, item.Name, item.UpdateFields
	})
	if err != nil {
		return EditDraftInput{}, err
	}
	laneRefs, err := validateNamedRefs("lanes", input.Lanes, func(item LaneDraftInput) (int, string, string, []string) {
		return item.ID, item.Ref, item.Name, item.UpdateFields
	})
	if err != nil {
		return EditDraftInput{}, err
	}
	trackRefs, err := validateNamedRefs("tracks", input.Tracks, func(item TrackDraftInput) (int, string, string, []string) {
		return item.ID, item.Ref, item.Name, item.UpdateFields
	})
	if err != nil {
		return EditDraftInput{}, err
	}
	for index := range input.Locations {
		input.Locations[index].Name = strings.TrimSpace(input.Locations[index].Name)
		if err := validateUpdateFields("locations", input.Locations[index].ID, input.Locations[index].UpdateFields, store.RundownDraftUpdateFields("Location")...); err != nil {
			return EditDraftInput{}, err
		}
	}
	for index := range input.Lanes {
		input.Lanes[index].Name = strings.TrimSpace(input.Lanes[index].Name)
		if input.Lanes[index].Location.ID < 0 {
			return EditDraftInput{}, invalid("lanes.location", "must contain exactly one stable ID or batch-local reference")
		}
		if err := validateUpdateFields("lanes", input.Lanes[index].ID, input.Lanes[index].UpdateFields, store.RundownDraftUpdateFields("Lane")...); err != nil {
			return EditDraftInput{}, err
		}
		if input.Lanes[index].ID == 0 || contains(input.Lanes[index].UpdateFields, "location") {
			if err := validateTarget("lanes.location", input.Lanes[index].Location, locationRefs); err != nil {
				return EditDraftInput{}, err
			}
		}
	}
	for index := range input.Tracks {
		input.Tracks[index].Name = strings.TrimSpace(input.Tracks[index].Name)
		if err := validateUpdateFields("tracks", input.Tracks[index].ID, input.Tracks[index].UpdateFields, store.RundownDraftUpdateFields("Track")...); err != nil {
			return EditDraftInput{}, err
		}
	}
	sessionRefs := make(map[string]struct{}, len(input.Sessions))
	for index := range input.Sessions {
		item := &input.Sessions[index]
		item.Title = strings.TrimSpace(item.Title)
		item.Speaker = strings.TrimSpace(item.Speaker)
		refs := draftRefs{lanes: laneRefs, locations: locationRefs, tracks: trackRefs, sessions: sessionRefs}
		if err := validateSessionDraftInput(*item, input.Lanes, refs); err != nil {
			return EditDraftInput{}, forSession(err, *item)
		}
	}
	return input, nil
}

// draftRefs holds the batch-local references that one Draft edit
// creates.
type draftRefs struct {
	lanes, locations, tracks, sessions map[string]struct{}
}

// forSession names the Session of a validation error, so that a refusal
// says which Session of the edit it refuses.
func forSession(err error, item SessionDraftInput) error {
	if invalid, named := errors.AsType[*ValidationError](err); named {
		invalid.SessionID, invalid.SessionRef = item.ID, item.Ref
	}
	return err
}

// validateSessionDraftInput validates one Session of a Draft edit. It adds
// the Ref of a creation to the Session references.
func validateSessionDraftInput(item SessionDraftInput, lanes []LaneDraftInput, refs draftRefs) error {
	if item.ID < 0 {
		return invalid("sessions.id", "must not be negative")
	}
	if item.ID == 0 {
		if err := validateRef("sessions.ref", item.Ref, refs.sessions); err != nil {
			return err
		}
	} else if item.Ref != "" {
		return invalid("sessions.ref", "must be empty for an update")
	}
	if err := validateUpdateFields(
		"sessions", item.ID, item.UpdateFields, store.RundownDraftUpdateFields("Session")...,
	); err != nil {
		return err
	}
	if item.ID == 0 {
		if err := validateSessionCreation(item, lanes); err != nil {
			return err
		}
	}
	if err := validateSessionUpdateFields(item); err != nil {
		return err
	}
	for _, check := range []struct {
		field   string
		refs    map[string]struct{}
		targets [][]TargetRef
	}{
		{"sessions.lanes", refs.lanes, [][]TargetRef{item.Lanes, item.AddLanes, item.RemoveLanes}},
		{"sessions.locations", refs.locations, [][]TargetRef{item.Locations, item.AddLocations, item.RemoveLocations}},
		{"sessions.tracks", refs.tracks, [][]TargetRef{item.Tracks, item.AddTracks, item.RemoveTracks}},
	} {
		for _, targets := range check.targets {
			for _, target := range targets {
				if err := validateTarget(check.field, target, check.refs); err != nil {
					return err
				}
			}
		}
	}
	for _, membership := range []struct {
		field       string
		add, remove []TargetRef
	}{{"lanes", item.AddLanes, item.RemoveLanes}, {"locations", item.AddLocations, item.RemoveLocations}, {"tracks", item.AddTracks, item.RemoveTracks}} {
		if err := validateMembershipOperations("sessions."+membership.field, membership.add, membership.remove); err != nil {
			return err
		}
	}
	return nil
}

func validateMembershipOperations(field string, additions, removals []TargetRef) error {
	seen := make(map[string]struct{}, len(additions)+len(removals))
	for _, target := range append(append([]TargetRef(nil), additions...), removals...) {
		key := target.Ref
		if target.ID > 0 {
			key = strconv.Itoa(target.ID)
		}
		if _, exists := seen[key]; exists {
			return invalid(field, "must not repeat or both add and remove one member")
		}
		seen[key] = struct{}{}
	}
	return nil
}

// ValidateSessionScalars applies the scalar Session rules to one Session
// and returns the first violation as a ValidationError. Import previews
// and Draft creations use it, so their answers name the same field as
// before the rules moved to package sessionrules.
func ValidateSessionScalars(item SessionDraftInput) error {
	if violations := sessionrules.ValidateScalars(sessionRulesInput(item)); len(violations) > 0 {
		return violationError(violations[0])
	}
	return nil
}

// sessionRulesInput converts a Session Draft input to the facts that the
// rules read, without memberships.
func sessionRulesInput(item SessionDraftInput) sessionrules.Session {
	return sessionrules.Session{
		Title: item.Title, Speaker: item.Speaker, Type: string(item.Type),
		AudienceVisibility: string(item.AudienceVisibility),
		PublicDetails:      item.PublicDetails, CrewNotes: item.CrewNotes,
		PlannedStart: item.PlannedStart, PlannedEnd: item.PlannedEnd,
		TimingPolicy:    string(item.TimingPolicy),
		MinimumDuration: item.MinimumDuration,
		StartBoundary:   string(item.StartBoundary), EndBoundary: string(item.EndBoundary),
		UploadDeadline: item.UploadDeadline, SubmissionDeadline: item.SubmissionDeadline,
		EntryDefault: string(item.EntryDefault),
	}
}

// validateSessionCreation applies every Session rule to a creation. The
// Lane count is the number of distinct Lanes. Without an explicit
// Location the store infers one from each Lane, and every Lane has a
// Location, so each distinct Lane Location counts once.
func validateSessionCreation(item SessionDraftInput, lanes []LaneDraftInput) error {
	session := sessionRulesInput(item)
	session.LaneCount = len(distinctTargets(item.Lanes))
	session.LocationCount = len(distinctTargets(item.Locations))
	if session.LocationCount == 0 {
		session.LocationCount = len(inferredLocations(item.Lanes, lanes))
	}
	if violations := sessionrules.Validate(session); len(violations) > 0 {
		return violationError(violations[0])
	}
	return nil
}

// inferredLocations returns a key for the Location of each Lane. A Lane
// that the edit creates names its Location target. An existing Lane names
// itself, because only the store knows its Location.
func inferredLocations(targets []TargetRef, lanes []LaneDraftInput) map[string]struct{} {
	created := make(map[string]TargetRef, len(lanes))
	for _, lane := range lanes {
		if lane.ID == 0 {
			created[lane.Ref] = lane.Location
		}
	}
	keys := make(map[string]struct{}, len(targets))
	for _, target := range targets {
		if location, exists := created[target.Ref]; target.Ref != "" && exists {
			keys["location:"+targetKey(location)] = struct{}{}
			continue
		}
		keys["lane:"+targetKey(target)] = struct{}{}
	}
	return keys
}

func distinctTargets(targets []TargetRef) map[string]struct{} {
	keys := make(map[string]struct{}, len(targets))
	for _, target := range targets {
		keys[targetKey(target)] = struct{}{}
	}
	return keys
}

func targetKey(target TargetRef) string {
	if target.ID != 0 {
		return strconv.Itoa(target.ID)
	}
	return "ref:" + target.Ref
}

// validateSessionUpdateFields applies the single-field rules to each fact
// that an update selects. The store applies the whole rule set to the
// Session that the update makes.
func validateSessionUpdateFields(item SessionDraftInput) error {
	if item.ID <= 0 {
		return nil
	}
	checks := []struct {
		field, name, rule, message string
		valid                      bool
	}{
		{"title", "sessions.title", sessionrules.RuleTitle, "must be 1 to 200 characters without control characters", sessionrules.ValidTitle(item.Title)},
		{"speaker", "sessions.speaker", sessionrules.RuleSpeaker, "must not exceed 200 characters", sessionrules.ValidSpeaker(item.Speaker)},
		{"public_details", "sessions.public_details", sessionrules.RulePublicDetails, "must not exceed 10000 characters", sessionrules.ValidPublicDetails(item.PublicDetails)},
		{"crew_notes", "sessions.crew_notes", sessionrules.RuleCrewNotes, "must not exceed 10000 characters", sessionrules.ValidCrewNotes(item.CrewNotes)},
		{"type", "sessions.type", sessionrules.RuleType, "must be a supported version-one Session type", sessionrules.ValidType(string(item.Type))},
		{"audience_visibility", "sessions.audience_visibility", sessionrules.RuleAudienceVisibility, "must be Public or CrewOnly", sessionrules.ValidAudienceVisibility(string(item.AudienceVisibility))},
		{"timing_policy", "sessions.timing_policy", sessionrules.RuleTimingPolicy, "must be FixedEnd, FixedDuration, or ManualEnd", sessionrules.ValidTimingPolicy(string(item.TimingPolicy))},
		{"start_boundary", "sessions.start_boundary", sessionrules.RuleBoundary, "must be Hard or Soft", sessionrules.ValidBoundary(string(item.StartBoundary))},
		{"end_boundary", "sessions.end_boundary", sessionrules.RuleBoundary, "must be Hard or Soft", sessionrules.ValidBoundary(string(item.EndBoundary))},
		{"minimum_duration", "sessions.minimum_duration", sessionrules.RuleMinimumDuration, "must not be negative", item.MinimumDuration >= 0},
		{
			"entry_default_disposition", "sessions.entry_default_disposition", sessionrules.RuleEntryDefault, "must be Pending or Included",
			item.EntryDefault == "" || sessionrules.ValidEntryDefault(string(item.EntryDefault)),
		},
	}
	for _, check := range checks {
		if contains(item.UpdateFields, check.field) && !check.valid {
			// Each fact has the name of its update field.
			return &ValidationError{Field: check.name, Message: check.message, Rule: check.rule, Facts: []string{check.field}}
		}
	}
	return nil
}

// ruleFields names the input field of each rule whose field is not its
// first fact.
var ruleFields = map[string]string{
	sessionrules.RuleBoundary:         "sessions.boundary",
	sessionrules.RuleCompetitionFacts: "sessions.submission_deadline",
}

// ViolationField returns the input field that a violation names: the
// field of the first fact that the rule reads.
func ViolationField(violation sessionrules.Violation) string {
	if field, named := ruleFields[violation.Rule]; named {
		return field
	}
	if len(violation.Facts) == 0 {
		return "sessions"
	}
	return "sessions." + violation.Facts[0]
}

func violationError(violation sessionrules.Violation) error {
	return &ValidationError{
		Field: ViolationField(violation), Message: violation.Message,
		Rule: violation.Rule, Facts: violation.Facts,
	}
}

func validateNamedRefs[T any](
	field string,
	items []T,
	values func(T) (int, string, string, []string),
) (map[string]struct{}, error) {
	refs := make(map[string]struct{}, len(items))
	for _, item := range items {
		id, ref, name, updateFields := values(item)
		if id < 0 {
			return nil, invalid(field+".id", "must not be negative")
		}
		if id == 0 {
			if err := validateRef(field+".ref", ref, refs); err != nil {
				return nil, err
			}
		} else if ref != "" {
			return nil, invalid(field+".ref", "must be empty for an update")
		}
		if (id == 0 || contains(updateFields, "name")) && !validText(strings.TrimSpace(name), 200) {
			return nil, invalid(field+".name", "must be 1 to 200 characters without control characters")
		}
	}
	return refs, nil
}

func validateUpdateFields(field string, id int, fields []string, allowed ...string) error {
	if id <= 0 {
		if len(fields) != 0 {
			return invalid(field+".update_mask", "must be empty for a creation")
		}
		return nil
	}
	if len(fields) == 0 {
		return invalid(field+".update_mask", "must select at least one field for an update")
	}
	seen := make(map[string]struct{}, len(fields))
	for _, candidate := range fields {
		if !contains(allowed, candidate) {
			return invalid(field+".update_mask", "contains an unsupported field")
		}
		if _, exists := seen[candidate]; exists {
			return invalid(field+".update_mask", "must not contain duplicate fields")
		}
		seen[candidate] = struct{}{}
	}
	return nil
}

func contains(values []string, wanted string) bool {
	return slices.Contains(values, wanted)
}

func validateRef(field, ref string, seen map[string]struct{}) error {
	if err := command.ValidateID(ref); err != nil {
		return invalid(field, "must be a unique visible batch-local reference")
	}
	if _, exists := seen[ref]; exists {
		return invalid(field, "must be unique within its entity type")
	}
	seen[ref] = struct{}{}
	return nil
}

func validateTarget(field string, target TargetRef, local map[string]struct{}) error {
	if target.ID < 0 || (target.ID > 0) == (target.Ref != "") {
		return invalid(field, "must contain exactly one stable ID or batch-local reference")
	}
	if target.Ref != "" {
		if _, exists := local[target.Ref]; !exists {
			return invalid(field, "references an unknown batch-local entity")
		}
	}
	return nil
}

func validText(value string, maximum int) bool {
	if value == "" || utf8.RuneCountInString(value) > maximum || !utf8.ValidString(value) {
		return false
	}
	for _, character := range value {
		if unicode.IsControl(character) {
			return false
		}
	}
	return true
}

func invalid(field, message string) error {
	return &ValidationError{Field: field, Message: message}
}

// EditDraftParams converts validated domain input to its atomic store operation.
func EditDraftParams(actorID int, input EditDraftInput, now time.Time) store.EditDraftParams {
	params := store.EditDraftParams{
		EventID: input.EventID, ActorAccountID: actorID,
		ExpectedDraftRevision: input.ExpectedDraftRevision, Now: now,
	}
	for _, item := range input.Locations {
		params.Locations = append(params.Locations, store.LocationDraftCreate{
			ID: item.ID, Ref: item.Ref, Name: item.Name, UpdateFields: item.UpdateFields,
		})
	}
	for _, item := range input.Lanes {
		params.Lanes = append(params.Lanes, store.LaneDraftCreate{
			ID: item.ID, Ref: item.Ref, Name: item.Name, Location: draftTarget(item.Location), UpdateFields: item.UpdateFields,
		})
	}
	for _, item := range input.Tracks {
		params.Tracks = append(params.Tracks, store.TrackDraftCreate{
			ID: item.ID, Ref: item.Ref, Name: item.Name, UpdateFields: item.UpdateFields,
		})
	}
	for _, item := range input.Sessions {
		created := store.SessionDraftCreate{
			ID: item.ID, Ref: item.Ref, Title: item.Title, Speaker: item.Speaker, Type: string(item.Type),
			AudienceVisibility: string(item.AudienceVisibility),
			PublicDetails:      item.PublicDetails, CrewNotes: item.CrewNotes,
			PlannedStart: item.PlannedStart.UTC(), PlannedEnd: item.PlannedEnd.UTC(),
			TimingPolicy:           string(item.TimingPolicy),
			MinimumDurationSeconds: int(item.MinimumDuration / time.Second),
			StartBoundary:          string(item.StartBoundary), EndBoundary: string(item.EndBoundary),
			UploadDeadline: item.UploadDeadline.UTC(), SubmissionDeadline: item.SubmissionDeadline.UTC(),
			EntryDefaultDisposition: string(item.EntryDefault),
			UpdateFields:            item.UpdateFields,
		}
		for _, target := range item.Lanes {
			created.Lanes = append(created.Lanes, draftTarget(target))
		}
		for _, target := range item.Locations {
			created.Locations = append(created.Locations, draftTarget(target))
		}
		for _, target := range item.Tracks {
			created.Tracks = append(created.Tracks, draftTarget(target))
		}
		for _, target := range item.AddLanes {
			created.AddLanes = append(created.AddLanes, draftTarget(target))
		}
		for _, target := range item.RemoveLanes {
			created.RemoveLanes = append(created.RemoveLanes, draftTarget(target))
		}
		for _, target := range item.AddLocations {
			created.AddLocations = append(created.AddLocations, draftTarget(target))
		}
		for _, target := range item.RemoveLocations {
			created.RemoveLocations = append(created.RemoveLocations, draftTarget(target))
		}
		for _, target := range item.AddTracks {
			created.AddTracks = append(created.AddTracks, draftTarget(target))
		}
		for _, target := range item.RemoveTracks {
			created.RemoveTracks = append(created.RemoveTracks, draftTarget(target))
		}
		params.Sessions = append(params.Sessions, created)
	}
	return params
}

func draftTarget(target TargetRef) store.DraftTarget {
	return store.DraftTarget{ID: target.ID, Ref: target.Ref}
}

func editDraftResult(stored store.EditDraftResult) EditDraftResult {
	result := EditDraftResult{DraftRevision: stored.DraftRevision, Changes: make([]DraftChange, 0, len(stored.Changes))}
	for _, change := range stored.Changes {
		result.Changes = append(result.Changes, DraftChange{
			ID: change.ID, Kind: change.Kind, TargetType: change.TargetType, TargetID: change.TargetID,
			FactKey: change.FactKey, Status: change.Status,
			CurrentValueJSON: change.CurrentValueJSON,
		})
	}
	return result
}
