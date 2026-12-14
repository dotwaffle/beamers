package store

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/dotwaffle/beamers/ent"
	"github.com/dotwaffle/beamers/ent/displayassignment"
	"github.com/dotwaffle/beamers/ent/displayoverride"
	"github.com/dotwaffle/beamers/ent/displayoverridestate"
	"github.com/dotwaffle/beamers/ent/event"
	"github.com/dotwaffle/beamers/ent/installation"
	"github.com/dotwaffle/beamers/internal/authz"
	"github.com/dotwaffle/beamers/internal/viewer"
)

var (
	// ErrDisplayOverrideScope means the actor cannot operate a target Display Group.
	ErrDisplayOverrideScope = errors.New("display override scope denied")
	// ErrDisplayOverrideInput means an Override command is malformed.
	ErrDisplayOverrideInput = errors.New("invalid display override")
	// ErrDisplayOverrideNotFound hides unknown and cross-Event Overrides.
	ErrDisplayOverrideNotFound = errors.New("display override not found")
	// ErrDisplayOverrideRevision means an Override changed after observation.
	ErrDisplayOverrideRevision = errors.New("display override revision conflict")
	// ErrStageMessageConfigurationRevision means preset configuration changed after observation.
	ErrStageMessageConfigurationRevision = errors.New("stage message configuration revision conflict")
)

// DisplayOverrideLocationScopeError refuses a Lane-targeted Override to an
// actor who holds the target Lane but not every other Lane in its Location.
// The Override reaches every Display in that Location, and those Displays
// also show the other Lanes there.
//
// The error names the Location, which the actor sees through the target
// Lane. It does not name the other Lanes, which the actor may not see. It
// wraps ErrDisplayOverrideScope, so it records the same rejection code.
type DisplayOverrideLocationScopeError struct {
	LocationName string
}

// Error implements error. A refused command records this text in its
// Command Receipt. The Location name goes between literal quotation marks
// without escapes, so a name that holds a quotation mark shows as written.
func (err *DisplayOverrideLocationScopeError) Error() string {
	return fmt.Sprintf(
		"%s: an Override on a Lane reaches every Display in Location \"%s\", "+
			"so it needs a grant on every Lane in that Location",
		ErrDisplayOverrideScope, err.LocationName,
	)
}

// Unwrap returns ErrDisplayOverrideScope.
func (err *DisplayOverrideLocationScopeError) Unwrap() error {
	return ErrDisplayOverrideScope
}

// DisplayOverrideKind is the closed initial Override vocabulary.
type DisplayOverrideKind string

const (
	// DisplayOverrideStageMessage is a crew-only Overlay.
	DisplayOverrideStageMessage DisplayOverrideKind = "StageMessage"
	// DisplayOverrideTechnicalDifficulties is a fullscreen Replace Override.
	DisplayOverrideTechnicalDifficulties DisplayOverrideKind = "TechnicalDifficulties"
	// DisplayOverrideUrgentNotice is an operational Replace or Overlay.
	DisplayOverrideUrgentNotice DisplayOverrideKind = "UrgentNotice"
	// DisplayOverrideEmergencyAlert is the highest-priority safety Replace.
	DisplayOverrideEmergencyAlert DisplayOverrideKind = "EmergencyAlert"
)

const degradedEmergencyIDFloor = 1_000_000_000

// DisplayOverrideTargetType is one supported logical or fixed target scope.
type DisplayOverrideTargetType string

const (
	// DisplayOverrideTargetEvent selects all assigned Displays for the Event.
	DisplayOverrideTargetEvent DisplayOverrideTargetType = "Event"
	// DisplayOverrideTargetPublic selects public Displays.
	DisplayOverrideTargetPublic DisplayOverrideTargetType = "Public"
	// DisplayOverrideTargetCrew selects crew Displays.
	DisplayOverrideTargetCrew DisplayOverrideTargetType = "Crew"
	// DisplayOverrideTargetLocation selects Displays assigned to one Location.
	DisplayOverrideTargetLocation DisplayOverrideTargetType = "Location"
	// DisplayOverrideTargetLane selects Displays consuming one Lane's Location.
	DisplayOverrideTargetLane DisplayOverrideTargetType = "Lane"
	// DisplayOverrideTargetProgramChannel selects Displays consuming one Program Channel.
	DisplayOverrideTargetProgramChannel DisplayOverrideTargetType = "ProgramChannel"
	// DisplayOverrideTargetDisplayGroup selects one custom Display Group.
	DisplayOverrideTargetDisplayGroup DisplayOverrideTargetType = "DisplayGroup"
	// DisplayOverrideTargetDisplay selects one fixed Display identity.
	DisplayOverrideTargetDisplay DisplayOverrideTargetType = "Display"
)

// DisplayOverridePresentation controls composition with lower-priority content.
type DisplayOverridePresentation string

const (
	// DisplayOverrideOverlay composes above the visible lower-priority content.
	DisplayOverrideOverlay DisplayOverridePresentation = "Overlay"
	// DisplayOverrideReplace suppresses lower-priority content.
	DisplayOverrideReplace DisplayOverridePresentation = "Replace"
)

// DisplayOverrideTarget identifies one logical or fixed scope.
type DisplayOverrideTarget struct {
	Type DisplayOverrideTargetType `json:"type"`
	ID   int                       `json:"id,omitempty"`
	Key  string                    `json:"key,omitempty"`
}

// ReserveDegradedEmergencyIDs reserves count Display Override IDs for the
// degraded Emergency Alerts of one process. It returns the floor, and the
// reserved block is (floor, floor+count].
//
// The floor is above each Display Override row, above each block that an
// earlier call reserved, and above degradedEmergencyIDFloor. The call sets
// the AUTOINCREMENT sequence of display_overrides to the end of the block
// in one write transaction. A durable Override then gets an ID above the
// block, and a later call reserves the next block. A Restore of an older
// Backup sets the sequence back to the value in that Backup.
func (installationStore *SQLite) ReserveDegradedEmergencyIDs(
	ctx context.Context,
	count int,
) (floor int, returnErr error) {
	if err := requireActor(ctx, "SQLite.ReserveDegradedEmergencyIDs"); err != nil {
		return 0, err
	}
	if count <= 0 {
		return 0, errors.New("degraded Emergency Alert ID block size must be positive")
	}

	transaction, err := installationStore.client.Tx(ctx)
	if err != nil {
		return 0, opaqueError("begin degraded Emergency Alert ID reservation", err)
	}
	defer func() {
		if returnErr != nil {
			returnErr = errors.Join(returnErr, transaction.Rollback())
		}
	}()
	used, err := highestDisplayOverrideID(ctx, transaction)
	if err != nil {
		return 0, opaqueError("load degraded Emergency Alert ID floor", err)
	}
	floor = max(degradedEmergencyIDFloor, used)
	if floor > math.MaxInt-count {
		return 0, errors.New("degraded Emergency Alert identity space is exhausted")
	}
	end := floor + count
	// sqlite_sequence has no unique key, so the write is an update, or an
	// insert when no row of display_overrides has used the sequence yet.
	updated, err := transaction.ExecContext(ctx,
		`UPDATE sqlite_sequence SET seq = ? WHERE name = 'display_overrides'`, end)
	if err != nil {
		return 0, opaqueError("reserve degraded Emergency Alert IDs", err)
	}
	if changed, rowsErr := updated.RowsAffected(); rowsErr != nil {
		return 0, opaqueError("reserve degraded Emergency Alert IDs", rowsErr)
	} else if changed == 0 {
		if _, err = transaction.ExecContext(ctx,
			`INSERT INTO sqlite_sequence (name, seq) VALUES ('display_overrides', ?)`, end,
		); err != nil {
			return 0, opaqueError("reserve degraded Emergency Alert IDs", err)
		}
	}
	if err = transaction.Commit(); err != nil {
		return 0, opaqueError("commit degraded Emergency Alert ID reservation", err)
	}
	return floor, nil
}

// highestDisplayOverrideID returns the highest Display Override ID that a
// row or the AUTOINCREMENT sequence of display_overrides holds, or zero.
func highestDisplayOverrideID(ctx context.Context, transaction *ent.Tx) (_ int, returnErr error) {
	const highest = `
SELECT MAX(
	COALESCE((SELECT seq FROM sqlite_sequence WHERE name = 'display_overrides'), 0),
	COALESCE((SELECT MAX(id) FROM display_overrides), 0)
)`
	rows, err := transaction.QueryContext(ctx, highest)
	if err != nil {
		return 0, err
	}
	defer func() {
		returnErr = errors.Join(returnErr, rows.Close())
	}()
	var used int
	if rows.Next() {
		if scanErr := rows.Scan(&used); scanErr != nil {
			return 0, scanErr
		}
	}
	return used, rows.Err()
}

// StageMessageEmphasis changes accessible styling without changing priority.
type StageMessageEmphasis string

const (
	// StageMessageNormal is routine information.
	StageMessageNormal StageMessageEmphasis = "Normal"
	// StageMessageAttention requests elevated attention.
	StageMessageAttention StageMessageEmphasis = "Attention"
	// StageMessageUrgent requests immediate attention without emergency semantics.
	StageMessageUrgent StageMessageEmphasis = "Urgent"
)

// MaxDisplayOverrideTextCharacters is the most characters that the text of
// a Display Override or a Stage Message Preset can have.
const MaxDisplayOverrideTextCharacters = 2000

// MaxStageMessagePresets is the most Stage Message Presets that one Event
// can have. No page configures presets, so no page can send more. 65,536
// bytes hold about 31 presets with 2,000 ASCII characters each.
const MaxStageMessagePresets = 32

// maxStageMessagePresetsBytes is the size of the Event field that holds the
// encoded presets.
const maxStageMessagePresetsBytes = 65536

// StageMessagePreset contains Event-configured activation defaults.
type StageMessagePreset struct {
	Key             string               `json:"key"`
	Text            string               `json:"text"`
	TargetGroupKey  string               `json:"target_group_key"`
	DurationSeconds int                  `json:"duration_seconds,omitempty"`
	Emphasis        StageMessageEmphasis `json:"emphasis"`
}

// StageMessageConfiguration is one Event's preset and duration configuration.
type StageMessageConfiguration struct {
	EventID                int                  `json:"event_id"`
	DefaultDurationSeconds int                  `json:"default_duration_seconds"`
	Presets                []StageMessagePreset `json:"presets"`
	Revision               int                  `json:"revision"`
}

// DisplayOverride is one durable Override activation.
type DisplayOverride struct {
	ID                 int                         `json:"id"`
	EventID            int                         `json:"event_id"`
	TargetGroupKey     string                      `json:"target_group_key"`
	Target             DisplayOverrideTarget       `json:"target"`
	Kind               DisplayOverrideKind         `json:"kind"`
	Presentation       DisplayOverridePresentation `json:"presentation"`
	Text               string                      `json:"text"`
	Emphasis           StageMessageEmphasis        `json:"emphasis"`
	PresetKey          string                      `json:"preset_key,omitempty"`
	UntilCleared       bool                        `json:"until_cleared"`
	ExpiresAt          time.Time                   `json:"expires_at,omitzero"`
	ClearedAt          time.Time                   `json:"cleared_at,omitzero"`
	Revision           int                         `json:"revision"`
	CreatedByAccountID int                         `json:"created_by_account_id"`
	CreatedAt          time.Time                   `json:"created_at"`
	Nondurable         bool                        `json:"nondurable,omitempty"`
	// RevealReconcileError is the text of the failure of the Reveal coverage reconcile
	// that an Emergency Alert write swallowed. The alert committed anyway.
	// It is set only on the result of that write, and the Command Receipt
	// does not hold it. The caller records it.
	RevealReconcileError string `json:"-"`
}

// DisplayOverrideResolvedDisplay is one currently resolved target member.
type DisplayOverrideResolvedDisplay struct {
	ID      int    `json:"id"`
	Name    string `json:"name"`
	ViewKey string `json:"view_key"`
}

// DisplayOverridePreview resolves an Override without activating it.
type DisplayOverridePreview struct {
	Kind           DisplayOverrideKind              `json:"kind"`
	Target         DisplayOverrideTarget            `json:"target"`
	TargetGroupKey string                           `json:"target_group_key"`
	Text           string                           `json:"text"`
	Emphasis       StageMessageEmphasis             `json:"emphasis"`
	Presentation   DisplayOverridePresentation      `json:"presentation"`
	UntilCleared   bool                             `json:"until_cleared"`
	ExpiresAt      time.Time                        `json:"expires_at,omitzero"`
	Displays       []DisplayOverrideResolvedDisplay `json:"displays"`
}

// ActiveDisplayOverride is one active Override with its currently resolved targets.
type ActiveDisplayOverride struct {
	DisplayOverride
	Displays []DisplayOverrideResolvedDisplay `json:"displays"`
}

// ConfigureStageMessagesParams replaces Event preset defaults.
type ConfigureStageMessagesParams struct {
	EventID, ExpectedRevision, DefaultDurationSeconds int
	Presets                                           []StageMessagePreset
}

// ActivateStageMessageParams selects a preset or free-form message.
type ActivateStageMessageParams struct {
	EventID, DurationSeconds int
	PresetKey, Text          string
	TargetGroupKey           string
	Emphasis                 StageMessageEmphasis
	UntilCleared             bool
	Now                      time.Time
}

// ActivateTechnicalDifficultiesParams creates a Replace Override.
type ActivateTechnicalDifficultiesParams struct {
	EventID        int
	TargetGroupKey string
	Text           string
	UntilCleared   bool
	Duration       time.Duration
	Now            time.Time
	// WriterAt is the clock that the writer reads inside the transaction.
	// The Reveal coverage reconcile uses it.
	WriterAt time.Time
}

// ActivatePriorityOverrideParams creates an Urgent Notice or Emergency Alert.
type ActivatePriorityOverrideParams struct {
	EventID                 int
	Target                  DisplayOverrideTarget
	Kind                    DisplayOverrideKind
	Presentation            DisplayOverridePresentation
	Text                    string
	UntilCleared            bool
	Duration                time.Duration
	Now                     time.Time
	ConfirmationFingerprint string
	// WriterAt is the clock that the writer reads inside the transaction.
	// The Reveal coverage reconcile uses it.
	WriterAt time.Time
}

// PreviewStageMessage resolves current Stage Message content and targets.
func (view DisplaysReader) PreviewStageMessage(
	ctx context.Context,
	params ActivateStageMessageParams,
) (DisplayOverridePreview, error) {
	if err := requireActor(ctx, "SQLite.PreviewStageMessage"); err != nil {
		return DisplayOverridePreview{}, err
	}

	found, err := view.s.activeOverrideEvent(ctx, params.EventID)
	if err != nil {
		return DisplayOverridePreview{}, err
	}
	resolved, err := resolveStageMessage(found, params)
	if err != nil {
		return DisplayOverridePreview{}, err
	}
	if !canOperateDisplayGroup(ctx, params.EventID, resolved.TargetGroupKey) {
		return DisplayOverridePreview{}, ErrDisplayOverrideScope
	}
	return view.s.previewDisplayOverride(
		ctx, resolved.EventID, resolved.TargetGroupKey, DisplayOverrideStageMessage,
		resolved.Text, resolved.Emphasis, resolved.UntilCleared,
		time.Duration(resolved.DurationSeconds)*time.Second, resolved.Now, true,
	)
}

// ResolveDisplayOverrideTargetScope returns the facts that target resolves
// to now, from durable state, as DisplayOverrideTargetScope states. It
// reads every row in one read transaction, so the Display assignments and
// the Program Channel routing come from the same committed state.
func (view DisplaysReader) ResolveDisplayOverrideTargetScope(
	ctx context.Context,
	eventID int,
	target DisplayOverrideTarget,
) (authz.Facts, error) {
	if err := requireActor(ctx, "SQLite.ResolveDisplayOverrideTargetScope"); err != nil {
		return authz.Facts{}, err
	}

	return withReadTx(ctx, view.s.readClient(), "Display Override target scope",
		func(transaction *ent.Tx) (authz.Facts, error) {
			return DisplayOverrideTargetScope(ctx, transaction.Client(), eventID, target)
		})
}

// ListActiveDisplayOverrides returns active Overrides and live target membership.
func (view DisplaysReader) ListActiveDisplayOverrides(
	ctx context.Context,
	eventID int,
	now time.Time,
) ([]ActiveDisplayOverride, error) {
	if err := requireActor(ctx, "SQLite.ListActiveDisplayOverrides"); err != nil {
		return []ActiveDisplayOverride(nil), err
	}

	if _, err := view.s.activeOverrideEvent(ctx, eventID); err != nil {
		return nil, err
	}
	found, err := view.s.client.DisplayOverride.Query().
		Where(
			displayoverride.EventIDEQ(eventID),
			displayoverride.ClearedAtIsNil(),
			displayoverride.Or(
				displayoverride.UntilClearedEQ(true),
				displayoverride.ExpiresAtGT(now),
			),
		).
		Order(ent.Desc(displayoverride.FieldCreatedAt), ent.Desc(displayoverride.FieldID)).
		All(ctx)
	if err != nil {
		return nil, opaqueError("list active Display Overrides", err)
	}
	identity, authenticated := viewer.FromContext(ctx)
	result := make([]ActiveDisplayOverride, 0, len(found))
	for _, item := range found {
		projected := displayOverride(item)
		if !authenticated {
			continue
		}
		scope, scopeErr := DisplayOverrideTargetScope(
			ctx, view.s.client, eventID, projected.Target,
		)
		if scopeErr != nil {
			return nil, scopeErr
		}
		if !authz.InScope(identity, scope) {
			continue
		}
		kind := DisplayOverrideKind(item.Kind.String())
		if kind == DisplayOverrideUrgentNotice || kind == DisplayOverrideEmergencyAlert {
			targets, targetErr := resolveOverrideTargets(
				ctx, view.s.client, eventID, projected.Target,
			)
			if targetErr != nil {
				return nil, targetErr
			}
			result = append(result, ActiveDisplayOverride{
				DisplayOverride: projected,
				Displays:        targets,
			})
			continue
		}
		preview, previewErr := view.s.previewDisplayOverride(
			ctx, eventID, item.TargetGroupKey, kind, item.Text,
			StageMessageEmphasis(item.Emphasis.String()), item.UntilCleared,
			0, now, kind == DisplayOverrideStageMessage,
		)
		if previewErr != nil {
			return nil, previewErr
		}
		result = append(result, ActiveDisplayOverride{
			DisplayOverride: projected,
			Displays:        preview.Displays,
		})
	}
	return result, nil
}

// PreviewTechnicalDifficulties resolves current Replace Override targets.
func (view DisplaysReader) PreviewTechnicalDifficulties(
	ctx context.Context,
	params ActivateTechnicalDifficultiesParams,
) (DisplayOverridePreview, error) {
	if err := requireActor(ctx, "SQLite.PreviewTechnicalDifficulties"); err != nil {
		return DisplayOverridePreview{}, err
	}

	if _, err := view.s.activeOverrideEvent(ctx, params.EventID); err != nil {
		return DisplayOverridePreview{}, err
	}
	params, err := normalizeTechnicalDifficulties(params)
	if err != nil {
		return DisplayOverridePreview{}, err
	}
	if !canOperateDisplayGroup(ctx, params.EventID, params.TargetGroupKey) {
		return DisplayOverridePreview{}, ErrDisplayOverrideScope
	}
	return view.s.previewDisplayOverride(
		ctx, params.EventID, params.TargetGroupKey, DisplayOverrideTechnicalDifficulties,
		params.Text, StageMessageNormal, params.UntilCleared, params.Duration, params.Now, false,
	)
}

// PreviewPriorityOverride resolves an Urgent Notice or Emergency Alert.
func (view DisplaysReader) PreviewPriorityOverride(
	ctx context.Context,
	params ActivatePriorityOverrideParams,
) (DisplayOverridePreview, error) {
	if err := requireActor(ctx, "SQLite.PreviewPriorityOverride"); err != nil {
		return DisplayOverridePreview{}, err
	}

	if _, err := view.s.activeOverrideEvent(ctx, params.EventID); err != nil {
		return DisplayOverridePreview{}, err
	}
	params, err := normalizePriorityOverride(params)
	if err != nil {
		return DisplayOverridePreview{}, err
	}
	identity, authenticated := viewer.FromContext(ctx)
	if !authenticated {
		return DisplayOverridePreview{}, ErrDisplayOverrideScope
	}
	scope, err := displayOverrideCommandScope(
		ctx, view.s.client, params.EventID, params.Target,
	)
	if err != nil {
		return DisplayOverridePreview{}, err
	}
	if !authz.InScope(identity, scope) ||
		params.Kind == DisplayOverrideEmergencyAlert &&
			!authz.Holds(identity, params.EventID, authz.EmergencyAlert) {
		return DisplayOverridePreview{}, ErrDisplayOverrideScope
	}
	targets, err := resolveOverrideTargets(
		ctx, view.s.client, params.EventID, params.Target,
	)
	if err != nil {
		return DisplayOverridePreview{}, err
	}
	result := priorityOverridePreview(params, targets)
	return result, nil
}

func priorityOverridePreview(
	params ActivatePriorityOverrideParams,
	targets []DisplayOverrideResolvedDisplay,
) DisplayOverridePreview {
	result := DisplayOverridePreview{
		Kind: params.Kind, Target: params.Target,
		TargetGroupKey: displayOverrideTargetKey(params.Target),
		Text:           params.Text, Emphasis: StageMessageNormal,
		Presentation: params.Presentation, UntilCleared: params.UntilCleared,
		Displays: targets,
	}
	if !params.UntilCleared {
		result.ExpiresAt = params.Now.Add(params.Duration)
	}
	return result
}

// DisplayOverridePreviewFingerprint binds normalized content and resolved targets.
// The fingerprint never falls back to a sentinel value: a marshal failure is
// reported so callers cannot compare one unusable fingerprint against another.
func DisplayOverridePreviewFingerprint(preview DisplayOverridePreview) (string, error) {
	encoded, err := json.Marshal(preview)
	if err != nil {
		return "", fmt.Errorf("fingerprint display override preview: %w", err)
	}
	return fmt.Sprintf("%x", sha256.Sum256(encoded)), nil
}

func (installationStore *SQLite) activeOverrideEvent(
	ctx context.Context,
	eventID int,
) (*ent.Event, error) {
	active, err := installationStore.client.Installation.Query().
		Where(installation.ActiveEventIDEQ(eventID)).
		Exist(ctx)
	if err != nil {
		return nil, opaqueError("load active Display Override Event", err)
	}
	if !active {
		return nil, ErrEventNotActive
	}
	found, err := installationStore.client.Event.Get(ctx, eventID)
	if ent.IsNotFound(err) {
		return nil, ErrDisplayOverrideNotFound
	}
	if err != nil {
		return nil, opaqueError("load Display Override Event", err)
	}
	return found, nil
}

func (installationStore *SQLite) previewDisplayOverride(
	ctx context.Context,
	eventID int,
	targetGroupKey string,
	kind DisplayOverrideKind,
	text string,
	emphasis StageMessageEmphasis,
	untilCleared bool,
	duration time.Duration,
	now time.Time,
	crewOnly bool,
) (DisplayOverridePreview, error) {
	assignments, err := installationStore.client.DisplayAssignment.Query().
		Where(displayassignment.EventIDEQ(eventID)).
		WithDisplay().
		All(ctx)
	if err != nil {
		return DisplayOverridePreview{}, opaqueError("resolve Display Override preview", err)
	}
	result := DisplayOverridePreview{
		Kind:           kind,
		Target:         DisplayOverrideTarget{Type: DisplayOverrideTargetDisplayGroup, Key: targetGroupKey},
		TargetGroupKey: targetGroupKey, Text: text, Emphasis: emphasis,
		Presentation: map[DisplayOverrideKind]DisplayOverridePresentation{
			DisplayOverrideStageMessage:          DisplayOverrideOverlay,
			DisplayOverrideTechnicalDifficulties: DisplayOverrideReplace,
		}[kind],
		UntilCleared: untilCleared, Displays: make([]DisplayOverrideResolvedDisplay, 0, len(assignments)),
	}
	if !untilCleared {
		result.ExpiresAt = now.Add(duration)
	}
	for _, assignment := range assignments {
		if !assignmentInDisplayGroup(assignment, targetGroupKey) ||
			(crewOnly && assignment.ViewKey != "stage-timer") {
			continue
		}
		foundDisplay, edgeErr := assignment.Edges.DisplayOrErr()
		if edgeErr != nil {
			return DisplayOverridePreview{}, opaqueError("load Display Override preview target", edgeErr)
		}
		result.Displays = append(result.Displays, DisplayOverrideResolvedDisplay{
			ID: foundDisplay.ID, Name: foundDisplay.Name, ViewKey: assignment.ViewKey,
		})
	}
	sort.Slice(result.Displays, func(first, second int) bool {
		return result.Displays[first].ID < result.Displays[second].ID
	})
	return result, nil
}

func resolveOverrideTargets(
	ctx context.Context,
	client *ent.Client,
	eventID int,
	target DisplayOverrideTarget,
) ([]DisplayOverrideResolvedDisplay, error) {
	assignments, err := client.DisplayAssignment.Query().
		Where(displayassignment.EventIDEQ(eventID)).
		WithDisplay().
		All(ctx)
	if err != nil {
		return nil, opaqueError("resolve Override target Assignments", err)
	}
	laneLocationID := 0
	if target.Type == DisplayOverrideTargetLane {
		reach, reachErr := loadLaneOverrideReach(ctx, client, eventID, target.ID)
		if reachErr != nil {
			return nil, reachErr
		}
		if reach.locationID == 0 {
			return nil, ErrDisplayOverrideInput
		}
		laneLocationID = reach.locationID
	}
	result := make([]DisplayOverrideResolvedDisplay, 0, len(assignments))
	for _, assignment := range assignments {
		matches, matchErr := overrideTargetMatchesAssignment(
			ctx, client, eventID, assignment, target, laneLocationID,
		)
		if matchErr != nil {
			return nil, matchErr
		}
		if !matches {
			continue
		}
		foundDisplay, edgeErr := assignment.Edges.DisplayOrErr()
		if edgeErr != nil {
			return nil, opaqueError("load Override target Display", edgeErr)
		}
		result = append(result, DisplayOverrideResolvedDisplay{
			ID: foundDisplay.ID, Name: foundDisplay.Name, ViewKey: assignment.ViewKey,
		})
	}
	sort.Slice(result, func(first, second int) bool {
		return result[first].ID < result[second].ID
	})
	return result, nil
}

func overrideTargetMatchesAssignment(
	ctx context.Context,
	client *ent.Client,
	eventID int,
	assignment *ent.DisplayAssignment,
	target DisplayOverrideTarget,
	laneLocationID int,
) (bool, error) {
	switch target.Type {
	case DisplayOverrideTargetEvent:
		return true, nil
	case DisplayOverrideTargetPublic:
		return assignment.ViewKey != "stage-timer", nil
	case DisplayOverrideTargetCrew:
		return assignment.ViewKey == "stage-timer", nil
	case DisplayOverrideTargetLocation:
		return assignment.LocationID == target.ID, nil
	case DisplayOverrideTargetLane:
		return assignment.LocationID == laneLocationID, nil
	case DisplayOverrideTargetProgramChannel:
		if assignment.ViewKey != "competition-output" {
			return false, nil
		}
		channelID, err := competitionOutputProgramChannelID(
			ctx, client, eventID, assignment.LocationID,
		)
		if err != nil {
			return false, err
		}
		return channelID == target.ID, nil
	case DisplayOverrideTargetDisplayGroup:
		return slices.Contains(assignment.DisplayGroupKeys, target.Key), nil
	case DisplayOverrideTargetDisplay:
		return assignment.DisplayID == target.ID, nil
	default:
		return false, ErrDisplayOverrideInput
	}
}

// ConfigureStageMessages replaces Event presets and the default expiry duration.
func (view DisplaysTx) ConfigureStageMessages(
	ctx context.Context,
	params ConfigureStageMessagesParams,
) (StageMessageConfiguration, error) {
	if err := requireActor(ctx, "CommandTx.ConfigureStageMessages"); err != nil {
		return StageMessageConfiguration{}, err
	}

	if params.DefaultDurationSeconds <= 0 || params.DefaultDurationSeconds > 24*60*60 ||
		len(params.Presets) > MaxStageMessagePresets {
		return StageMessageConfiguration{}, ErrDisplayOverrideInput
	}
	presets := slices.Clone(params.Presets)
	sort.Slice(presets, func(first, second int) bool {
		return presets[first].Key < presets[second].Key
	})
	for index, preset := range presets {
		presets[index] = normalizeStageMessagePreset(preset)
		if !validStageMessagePreset(presets[index]) ||
			(index > 0 && presets[index-1].Key == presets[index].Key) {
			return StageMessageConfiguration{}, ErrDisplayOverrideInput
		}
	}
	// The encoder escapes some characters, so the size of the encoded
	// presets, not their character count, must fit the field.
	encoded, err := json.Marshal(presets)
	if err != nil {
		return StageMessageConfiguration{}, opaqueError("encode Stage Message presets", err)
	}
	if len(encoded) > maxStageMessagePresetsBytes {
		return StageMessageConfiguration{}, ErrDisplayOverrideInput
	}
	found, err := view.tx.transaction.Event.Query().
		Where(event.IDEQ(params.EventID)).
		Only(ctx)
	if ent.IsNotFound(err) {
		return StageMessageConfiguration{}, ErrDisplayOverrideNotFound
	}
	if err != nil {
		return StageMessageConfiguration{}, opaqueError("load Stage Message configuration", err)
	}
	if found.StageMessageConfigurationRevision != params.ExpectedRevision {
		configuration, decodeErr := stageMessageConfiguration(found)
		if decodeErr != nil {
			return StageMessageConfiguration{}, decodeErr
		}
		return configuration, ErrStageMessageConfigurationRevision
	}
	updated, err := found.Update().
		SetStageMessagePresets(string(encoded)).
		SetStageMessageDefaultDurationSeconds(params.DefaultDurationSeconds).
		AddStageMessageConfigurationRevision(1).
		Save(ctx)
	if err != nil {
		return StageMessageConfiguration{}, opaqueError("configure Stage Messages", err)
	}
	return stageMessageConfiguration(updated)
}

// ActivateStageMessage resolves one preset or free-form crew Overlay.
func (view DisplaysTx) ActivateStageMessage(
	ctx context.Context,
	params ActivateStageMessageParams,
) (DisplayOverride, error) {
	if err := requireActor(ctx, "CommandTx.ActivateStageMessage"); err != nil {
		return DisplayOverride{}, err
	}

	if err := view.tx.requireActiveEvent(ctx, params.EventID); err != nil {
		return DisplayOverride{}, err
	}
	foundEvent, err := view.tx.transaction.Event.Get(ctx, params.EventID)
	if ent.IsNotFound(err) {
		return DisplayOverride{}, ErrDisplayOverrideNotFound
	}
	if err != nil {
		return DisplayOverride{}, opaqueError("load Stage Message Event", err)
	}
	resolved, err := resolveStageMessage(foundEvent, params)
	if err != nil {
		return DisplayOverride{}, err
	}
	if !canOperateDisplayGroup(ctx, params.EventID, resolved.TargetGroupKey) {
		return DisplayOverride{}, ErrDisplayOverrideScope
	}
	return view.tx.activateDisplayOverride(
		ctx,
		params.EventID,
		resolved.TargetGroupKey,
		DisplayOverrideStageMessage,
		resolved.Text,
		resolved.Emphasis,
		resolved.PresetKey,
		resolved.UntilCleared,
		time.Duration(resolved.DurationSeconds)*time.Second,
		params.Now,
		true,
	)
}

// ActivateTechnicalDifficulties creates one display-only Replace Override.
func (view DisplaysTx) ActivateTechnicalDifficulties(
	ctx context.Context,
	params ActivateTechnicalDifficultiesParams,
) (DisplayOverride, error) {
	if err := requireActor(ctx, "CommandTx.ActivateTechnicalDifficulties"); err != nil {
		return DisplayOverride{}, err
	}

	if err := view.tx.requireActiveEvent(ctx, params.EventID); err != nil {
		return DisplayOverride{}, err
	}
	params, err := normalizeTechnicalDifficulties(params)
	if err != nil {
		return DisplayOverride{}, err
	}
	if !canOperateDisplayGroup(ctx, params.EventID, params.TargetGroupKey) {
		return DisplayOverride{}, ErrDisplayOverrideScope
	}
	activated, err := view.tx.activateDisplayOverride(
		ctx,
		params.EventID,
		params.TargetGroupKey,
		DisplayOverrideTechnicalDifficulties,
		params.Text,
		StageMessageNormal,
		"",
		params.UntilCleared,
		params.Duration,
		params.Now,
		false,
	)
	if err != nil {
		return DisplayOverride{}, err
	}
	if pauseErr := view.tx.reconcilePrizegivingRevealPauses(
		ctx, params.EventID, params.WriterAt,
	); pauseErr != nil {
		return DisplayOverride{}, pauseErr
	}
	return activated, nil
}

// ActivatePriorityOverride creates an Urgent Notice or Emergency Alert.
func (view DisplaysTx) ActivatePriorityOverride(
	ctx context.Context,
	params ActivatePriorityOverrideParams,
) (DisplayOverride, error) {
	if err := requireActor(ctx, "CommandTx.ActivatePriorityOverride"); err != nil {
		return DisplayOverride{}, err
	}

	if err := view.tx.requireActiveEvent(ctx, params.EventID); err != nil {
		return DisplayOverride{}, err
	}
	params, err := normalizePriorityOverride(params)
	if err != nil {
		return DisplayOverride{}, err
	}
	targets, err := resolveOverrideTargets(
		ctx, view.tx.transaction.Client(), params.EventID, params.Target,
	)
	if err != nil {
		return DisplayOverride{}, err
	}
	if params.Kind == DisplayOverrideEmergencyAlert {
		fingerprint, fingerprintErr := DisplayOverridePreviewFingerprint(
			priorityOverridePreview(params, targets),
		)
		if fingerprintErr != nil {
			return DisplayOverride{}, opaqueError(
				"confirm Emergency Alert", fingerprintErr,
			)
		}
		if fingerprint != params.ConfirmationFingerprint {
			return DisplayOverride{}, ErrDisplayOverrideRevision
		}
	}
	create := view.tx.transaction.DisplayOverride.Create().
		SetEventID(params.EventID).
		SetTargetGroupKey(displayOverrideTargetKey(params.Target)).
		SetTargetType(displayoverride.TargetType(params.Target.Type)).
		SetTargetID(params.Target.ID).
		SetKind(displayoverride.Kind(params.Kind)).
		SetPresentation(displayoverride.Presentation(params.Presentation)).
		SetText(params.Text).
		SetEmphasis(displayoverride.EmphasisNormal).
		SetUntilCleared(params.UntilCleared).
		SetCreatedByAccountID(viewerAccountID(ctx)).
		SetCreatedAt(params.Now)
	if !params.UntilCleared {
		create.SetExpiresAt(params.Now.Add(params.Duration))
	}
	created, err := create.Save(ctx)
	if err != nil {
		return DisplayOverride{}, opaqueError("activate priority Display Override", err)
	}
	activated := displayOverride(created)
	if params.Presentation == DisplayOverrideReplace {
		swallowed, err := view.tx.reconcileOverrideRevealPauses(
			ctx, params.EventID, params.WriterAt, params.Kind,
		)
		if err != nil {
			return DisplayOverride{}, err
		}
		activated.RevealReconcileError = swallowedText(swallowed)
	}
	return activated, nil
}

func normalizePriorityOverride(
	params ActivatePriorityOverrideParams,
) (ActivatePriorityOverrideParams, error) {
	params.Text = strings.TrimSpace(params.Text)
	params.Target.Key = strings.TrimSpace(params.Target.Key)
	if params.Text == "" || utf8.RuneCountInString(params.Text) > MaxDisplayOverrideTextCharacters ||
		!validDisplayOverrideTarget(params.Target) {
		return ActivatePriorityOverrideParams{}, ErrDisplayOverrideInput
	}
	switch params.Kind {
	case DisplayOverrideUrgentNotice:
		if params.Presentation != DisplayOverrideOverlay &&
			params.Presentation != DisplayOverrideReplace ||
			!params.UntilCleared && (params.Duration <= 0 || params.Duration > 24*time.Hour) {
			return ActivatePriorityOverrideParams{}, ErrDisplayOverrideInput
		}
	case DisplayOverrideEmergencyAlert:
		if params.Presentation != DisplayOverrideReplace ||
			!params.UntilCleared || params.Duration != 0 {
			return ActivatePriorityOverrideParams{}, ErrDisplayOverrideInput
		}
	default:
		return ActivatePriorityOverrideParams{}, ErrDisplayOverrideInput
	}
	return params, nil
}

func validDisplayOverrideTarget(target DisplayOverrideTarget) bool {
	switch target.Type {
	case DisplayOverrideTargetEvent, DisplayOverrideTargetPublic, DisplayOverrideTargetCrew:
		return target.ID == 0 && target.Key == ""
	case DisplayOverrideTargetLocation, DisplayOverrideTargetLane,
		DisplayOverrideTargetProgramChannel, DisplayOverrideTargetDisplay:
		return target.ID > 0 && target.Key == ""
	case DisplayOverrideTargetDisplayGroup:
		return target.ID == 0 && validDisplayGroupKey(target.Key)
	default:
		return false
	}
}

func displayOverrideTargetKey(target DisplayOverrideTarget) string {
	switch target.Type {
	case DisplayOverrideTargetEvent:
		return "event"
	case DisplayOverrideTargetPublic:
		return "public"
	case DisplayOverrideTargetCrew:
		return "crew"
	case DisplayOverrideTargetDisplayGroup:
		return target.Key
	case DisplayOverrideTargetLocation, DisplayOverrideTargetLane,
		DisplayOverrideTargetProgramChannel, DisplayOverrideTargetDisplay:
		return strings.ToLower(string(target.Type)) + ":" + strconv.Itoa(target.ID)
	default:
		return ""
	}
}

func normalizeTechnicalDifficulties(
	params ActivateTechnicalDifficultiesParams,
) (ActivateTechnicalDifficultiesParams, error) {
	params.TargetGroupKey = strings.TrimSpace(params.TargetGroupKey)
	params.Text = strings.TrimSpace(params.Text)
	if params.Text == "" {
		params.Text = "Technical Difficulties\nPlease wait while the issue is resolved."
	}
	if !validDisplayGroupKey(params.TargetGroupKey) ||
		utf8.RuneCountInString(params.Text) > MaxDisplayOverrideTextCharacters ||
		(!params.UntilCleared && (params.Duration <= 0 || params.Duration > 24*time.Hour)) {
		return ActivateTechnicalDifficultiesParams{}, ErrDisplayOverrideInput
	}
	return params, nil
}

func (transaction *CommandTx) activateDisplayOverride(
	ctx context.Context,
	eventID int,
	targetGroupKey string,
	kind DisplayOverrideKind,
	text string,
	emphasis StageMessageEmphasis,
	presetKey string,
	untilCleared bool,
	duration time.Duration,
	now time.Time,
	crewOnly bool,
) (DisplayOverride, error) {
	if kind == DisplayOverrideStageMessage {
		replaced, err := transaction.transaction.DisplayOverride.Query().
			Where(
				displayoverride.EventIDEQ(eventID),
				displayoverride.KindEQ(displayoverride.KindStageMessage),
				displayoverride.TargetGroupKeyEQ(targetGroupKey),
				displayoverride.ClearedAtIsNil(),
			).
			All(ctx)
		if err != nil {
			return DisplayOverride{}, opaqueError("load replaced Stage Messages", err)
		}
		for _, previous := range replaced {
			if _, err = previous.Update().
				SetClearedAt(now).
				AddRevision(1).
				Save(ctx); err != nil {
				return DisplayOverride{}, opaqueError("replace current Stage Message", err)
			}
		}
	}
	assignments, err := transaction.transaction.DisplayAssignment.Query().
		Where(displayassignment.EventIDEQ(eventID)).
		All(ctx)
	if err != nil {
		return DisplayOverride{}, opaqueError("resolve Display Override target", err)
	}
	displayIDs := make([]int, 0, len(assignments))
	for _, assignment := range assignments {
		if assignmentInDisplayGroup(assignment, targetGroupKey) &&
			(!crewOnly || assignment.ViewKey == "stage-timer") {
			displayIDs = append(displayIDs, assignment.DisplayID)
		}
	}
	create := transaction.transaction.DisplayOverride.Create().
		SetEventID(eventID).
		SetTargetGroupKey(targetGroupKey).
		SetKind(displayoverride.Kind(kind)).
		SetPresentation(map[DisplayOverrideKind]displayoverride.Presentation{
			DisplayOverrideStageMessage:          displayoverride.PresentationOverlay,
			DisplayOverrideTechnicalDifficulties: displayoverride.PresentationReplace,
		}[kind]).
		SetText(text).
		SetEmphasis(displayoverride.Emphasis(emphasis)).
		SetPresetKey(presetKey).
		SetUntilCleared(untilCleared).
		SetCreatedByAccountID(viewerAccountID(ctx)).
		SetCreatedAt(now)
	if !untilCleared {
		create.SetExpiresAt(now.Add(duration))
	}
	created, err := create.Save(ctx)
	if err != nil {
		return DisplayOverride{}, opaqueError("activate Display Override", err)
	}
	for _, displayID := range displayIDs {
		if selectErr := transaction.selectDisplayOverride(
			ctx, eventID, displayID, kind, created.ID, now,
		); selectErr != nil {
			return DisplayOverride{}, selectErr
		}
	}
	return displayOverride(created), nil
}

func (transaction *CommandTx) selectDisplayOverride(
	ctx context.Context,
	eventID, displayID int,
	kind DisplayOverrideKind,
	overrideID int,
	now time.Time,
) error {
	found, err := transaction.transaction.DisplayOverrideState.Query().
		Where(
			displayoverridestate.EventIDEQ(eventID),
			displayoverridestate.DisplayIDEQ(displayID),
			displayoverridestate.KindEQ(displayoverridestate.Kind(kind)),
		).
		Only(ctx)
	switch {
	case ent.IsNotFound(err):
		_, err = transaction.transaction.DisplayOverrideState.Create().
			SetEventID(eventID).
			SetDisplayID(displayID).
			SetOverrideID(overrideID).
			SetKind(displayoverridestate.Kind(kind)).
			SetUpdatedAt(now).
			Save(ctx)
	case err == nil:
		_, err = found.Update().
			SetOverrideID(overrideID).
			AddRevision(1).
			SetUpdatedAt(now).
			Save(ctx)
	}
	if err != nil {
		return opaqueError("select current Display Override", err)
	}
	return nil
}

// ClearDisplayOverride clears one exact activation without mutating normal
// Display state. The clear time is now. The Reveal coverage reconcile uses
// writerAt, the clock that the writer reads inside the transaction.
func (view DisplaysTx) ClearDisplayOverride(
	ctx context.Context,
	eventID, overrideID, expectedRevision int,
	now, writerAt time.Time,
	confirmedEmergency bool,
) (DisplayOverride, error) {
	if err := requireActor(ctx, "CommandTx.ClearDisplayOverride"); err != nil {
		return DisplayOverride{}, err
	}

	found, err := view.tx.transaction.DisplayOverride.Query().
		Where(
			displayoverride.IDEQ(overrideID),
			displayoverride.EventIDEQ(eventID),
		).
		Only(ctx)
	if ent.IsNotFound(err) {
		return DisplayOverride{}, ErrDisplayOverrideNotFound
	}
	if err != nil {
		return DisplayOverride{}, opaqueError("load Display Override", err)
	}
	if found.Revision != expectedRevision {
		return displayOverride(found), ErrDisplayOverrideRevision
	}
	if DisplayOverrideKind(found.Kind.String()) == DisplayOverrideEmergencyAlert &&
		!confirmedEmergency {
		return DisplayOverride{}, ErrDisplayOverrideInput
	}
	updated, err := found.Update().
		SetClearedAt(now).
		AddRevision(1).
		Save(ctx)
	if err != nil {
		return DisplayOverride{}, opaqueError("clear Display Override", err)
	}
	if DisplayOverrideKind(found.Kind.String()) != DisplayOverrideStageMessage {
		if _, err = view.tx.transaction.DisplayOverrideState.Delete().
			Where(displayoverridestate.OverrideIDEQ(found.ID)).
			Exec(ctx); err != nil {
			return DisplayOverride{}, opaqueError("clear current Display Override selections", err)
		}
	}
	cleared := displayOverride(updated)
	if DisplayOverridePresentation(found.Presentation.String()) == DisplayOverrideReplace {
		swallowed, err := view.tx.reconcileOverrideRevealPauses(
			ctx, eventID, writerAt, DisplayOverrideKind(found.Kind.String()),
		)
		if err != nil {
			return DisplayOverride{}, err
		}
		cleared.RevealReconcileError = swallowedText(swallowed)
	}
	return cleared, nil
}

// PersistDegradedEmergencyAlertParams is one degraded Emergency Alert
// transition to persist after storage recovery.
type PersistDegradedEmergencyAlertParams struct {
	// Outcome is the activation or the clear that the process accepted.
	Outcome DisplayOverride
	// Clear is the clear of an activation that the synchronized degraded
	// state already holds. It is zero when no clear is paired with the
	// activation.
	// The activation is then persisted already cleared, so it never adds
	// coverage. The caller records the Command Receipt of the clear in the
	// same transaction.
	Clear DisplayOverride
	// WriterAt is the clock that the writer reads inside the transaction.
	// A degraded Emergency Alert pauses a Reveal only from this time.
	WriterAt time.Time
}

// PersistDegradedEmergencyAlert installs one previously accepted process-owned
// Emergency Alert transition without re-resolving authority or target
// membership after storage recovery.
func (view DisplaysTx) PersistDegradedEmergencyAlert(
	ctx context.Context,
	params PersistDegradedEmergencyAlertParams,
) (DisplayOverride, error) {
	if err := requireActor(ctx, "CommandTx.PersistDegradedEmergencyAlert"); err != nil {
		return DisplayOverride{}, err
	}

	outcome := params.Outcome
	if !validDegradedEmergencyAlert(outcome) {
		return DisplayOverride{}, ErrDisplayOverrideInput
	}
	var persisted DisplayOverride
	var err error
	if outcome.ClearedAt.IsZero() {
		persisted, err = view.tx.insertDegradedEmergencyAlert(ctx, outcome, params.Clear)
	} else {
		persisted, err = view.tx.clearDegradedEmergencyAlert(ctx, outcome)
	}
	if err != nil {
		return DisplayOverride{}, err
	}
	swallowed, pauseErr := view.tx.reconcileEmergencyRevealPauses(
		ctx, outcome.EventID, params.WriterAt,
	)
	if pauseErr != nil {
		return DisplayOverride{}, pauseErr
	}
	persisted.RevealReconcileError = swallowedText(swallowed)
	return persisted, nil
}

func validDegradedEmergencyAlert(outcome DisplayOverride) bool {
	return outcome.Nondurable &&
		outcome.ID > 0 &&
		outcome.EventID > 0 &&
		outcome.CreatedByAccountID > 0 &&
		!outcome.CreatedAt.IsZero() &&
		outcome.Kind == DisplayOverrideEmergencyAlert &&
		outcome.Presentation == DisplayOverrideReplace &&
		outcome.UntilCleared &&
		outcome.TargetGroupKey == displayOverrideTargetKey(outcome.Target)
}

// clearDegradedEmergencyAlert persists one degraded clear.
func (transaction *CommandTx) clearDegradedEmergencyAlert(
	ctx context.Context,
	outcome DisplayOverride,
) (DisplayOverride, error) {
	found, err := transaction.transaction.DisplayOverride.Get(ctx, outcome.ID)
	if ent.IsNotFound(err) {
		return DisplayOverride{}, ErrDisplayOverrideNotFound
	}
	if err != nil {
		return DisplayOverride{}, opaqueError("load degraded Emergency Alert", err)
	}
	if found.EventID != outcome.EventID ||
		DisplayOverrideKind(found.Kind.String()) != DisplayOverrideEmergencyAlert {
		return displayOverride(found), ErrDisplayOverrideRevision
	}
	if found.Revision+1 != outcome.Revision || found.ClearedAt != nil {
		return displayOverride(found), ErrDisplayOverrideRevision
	}
	updated, err := found.Update().
		SetClearedAt(outcome.ClearedAt).
		SetRevision(outcome.Revision).
		Save(ctx)
	if err != nil {
		return DisplayOverride{}, opaqueError("persist degraded Emergency clear", err)
	}
	return displayOverride(updated), nil
}

// insertDegradedEmergencyAlert persists one degraded activation. With a
// clear, it stores the row already cleared.
func (transaction *CommandTx) insertDegradedEmergencyAlert(
	ctx context.Context,
	outcome DisplayOverride,
	synchronizedClear DisplayOverride,
) (DisplayOverride, error) {
	if outcome.Revision != 1 {
		return DisplayOverride{}, ErrDisplayOverrideRevision
	}
	revision := outcome.Revision
	var clearedAt any
	if synchronizedClear.ID != 0 {
		if synchronizedClear.ID != outcome.ID || synchronizedClear.EventID != outcome.EventID ||
			synchronizedClear.ClearedAt.IsZero() || synchronizedClear.Revision != outcome.Revision+1 {
			return DisplayOverride{}, ErrDisplayOverrideRevision
		}
		revision, clearedAt = synchronizedClear.Revision, synchronizedClear.ClearedAt
	}
	const insert = `
INSERT INTO display_overrides (
	id, target_group_key, kind, text, emphasis, preset_key,
	until_cleared, expires_at, cleared_at, revision,
	created_by_account_id, created_at, event_id,
	target_type, target_id, presentation
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`
	if _, err := transaction.transaction.ExecContext(
		ctx,
		insert,
		outcome.ID,
		outcome.TargetGroupKey,
		string(outcome.Kind),
		outcome.Text,
		string(outcome.Emphasis),
		nil,
		outcome.UntilCleared,
		nil,
		clearedAt,
		revision,
		outcome.CreatedByAccountID,
		outcome.CreatedAt,
		outcome.EventID,
		string(outcome.Target.Type),
		outcome.Target.ID,
		string(outcome.Presentation),
	); err != nil {
		return DisplayOverride{}, opaqueError("persist degraded Emergency activation", err)
	}
	found, err := transaction.transaction.DisplayOverride.Get(ctx, outcome.ID)
	if err != nil {
		return DisplayOverride{}, opaqueError("load persisted degraded Emergency Alert", err)
	}
	return displayOverride(found), nil
}

func (transaction *CommandTx) syncDisplayOverridesForAssignment(
	ctx context.Context,
	assignment DisplayAssignment,
	now time.Time,
) error {
	for _, kind := range []DisplayOverrideKind{
		DisplayOverrideStageMessage,
		DisplayOverrideTechnicalDifficulties,
	} {
		query := transaction.transaction.DisplayOverride.Query().
			Where(
				displayoverride.EventIDEQ(assignment.EventID),
				displayoverride.KindEQ(displayoverride.Kind(kind)),
				displayoverride.ClearedAtIsNil(),
				displayoverride.Or(
					displayoverride.UntilClearedEQ(true),
					displayoverride.ExpiresAtGT(now),
				),
			).
			Order(ent.Desc(displayoverride.FieldCreatedAt), ent.Desc(displayoverride.FieldID))
		found, err := query.All(ctx)
		if err != nil {
			return opaqueError("load current Display Group Overrides", err)
		}
		state, stateErr := transaction.transaction.DisplayOverrideState.Query().
			Where(
				displayoverridestate.EventIDEQ(assignment.EventID),
				displayoverridestate.DisplayIDEQ(assignment.DisplayID),
				displayoverridestate.KindEQ(displayoverridestate.Kind(kind)),
			).
			Only(ctx)
		if stateErr != nil && !ent.IsNotFound(stateErr) {
			return opaqueError("load reassigned Display Override", stateErr)
		}
		floor := 0
		if kind == DisplayOverrideStageMessage && stateErr == nil {
			floor = state.OverrideID
		}
		selected := 0
		for _, candidate := range found {
			if candidate.ID >= floor &&
				assignmentInDisplayGroupValue(assignment, candidate.TargetGroupKey) &&
				(kind != DisplayOverrideStageMessage || assignment.ViewKey == "stage-timer") {
				selected = candidate.ID
				break
			}
		}
		if selected == 0 {
			if stateErr == nil && kind != DisplayOverrideStageMessage {
				if deleteErr := transaction.transaction.DisplayOverrideState.DeleteOne(state).
					Exec(ctx); deleteErr != nil {
					return opaqueError("clear reassigned Display Override", deleteErr)
				}
			}
			continue
		}
		if stateErr == nil && state.OverrideID == selected {
			continue
		}
		if selectErr := transaction.selectDisplayOverride(
			ctx, assignment.EventID, assignment.DisplayID, kind, selected, now,
		); selectErr != nil {
			return selectErr
		}
	}
	return nil
}

func resolveStageMessage(
	found *ent.Event,
	params ActivateStageMessageParams,
) (ActivateStageMessageParams, error) {
	params.PresetKey = strings.TrimSpace(params.PresetKey)
	params.Text = strings.TrimSpace(params.Text)
	params.TargetGroupKey = strings.TrimSpace(params.TargetGroupKey)
	if params.PresetKey != "" {
		var presets []StageMessagePreset
		if err := json.Unmarshal([]byte(found.StageMessagePresets), &presets); err != nil {
			return ActivateStageMessageParams{}, opaqueError("decode Stage Message presets", err)
		}
		var selected *StageMessagePreset
		for index := range presets {
			if presets[index].Key == params.PresetKey {
				selected = &presets[index]
				break
			}
		}
		if selected == nil {
			return ActivateStageMessageParams{}, ErrDisplayOverrideInput
		}
		if params.Text == "" {
			params.Text = selected.Text
		}
		if params.TargetGroupKey == "" {
			params.TargetGroupKey = selected.TargetGroupKey
		}
		if params.DurationSeconds == 0 {
			params.DurationSeconds = selected.DurationSeconds
		}
		if params.Emphasis == "" {
			params.Emphasis = selected.Emphasis
		}
	}
	if params.DurationSeconds == 0 {
		params.DurationSeconds = found.StageMessageDefaultDurationSeconds
	}
	if params.Emphasis == "" {
		params.Emphasis = StageMessageNormal
	}
	if params.Text == "" || utf8.RuneCountInString(params.Text) > MaxDisplayOverrideTextCharacters ||
		!validDisplayGroupKey(params.TargetGroupKey) ||
		!validStageMessageEmphasis(params.Emphasis) ||
		(!params.UntilCleared &&
			(params.DurationSeconds <= 0 || params.DurationSeconds > 24*60*60)) {
		return ActivateStageMessageParams{}, ErrDisplayOverrideInput
	}
	return params, nil
}

func stageMessageConfiguration(found *ent.Event) (StageMessageConfiguration, error) {
	var presets []StageMessagePreset
	if err := json.Unmarshal([]byte(found.StageMessagePresets), &presets); err != nil {
		return StageMessageConfiguration{}, opaqueError("decode Stage Message presets", err)
	}
	return StageMessageConfiguration{
		EventID: found.ID, DefaultDurationSeconds: found.StageMessageDefaultDurationSeconds,
		Presets: presets, Revision: found.StageMessageConfigurationRevision,
	}, nil
}

func normalizeStageMessagePreset(preset StageMessagePreset) StageMessagePreset {
	preset.Key = strings.TrimSpace(preset.Key)
	preset.Text = strings.TrimSpace(preset.Text)
	preset.TargetGroupKey = strings.TrimSpace(preset.TargetGroupKey)
	if preset.Emphasis == "" {
		preset.Emphasis = StageMessageNormal
	}
	return preset
}

func validStageMessagePreset(preset StageMessagePreset) bool {
	return validDisplayGroupKey(preset.Key) &&
		preset.Text != "" && utf8.RuneCountInString(preset.Text) <= MaxDisplayOverrideTextCharacters &&
		validDisplayGroupKey(preset.TargetGroupKey) &&
		preset.DurationSeconds >= 0 && preset.DurationSeconds <= 24*60*60 &&
		validStageMessageEmphasis(preset.Emphasis)
}

func validStageMessageEmphasis(emphasis StageMessageEmphasis) bool {
	return emphasis == StageMessageNormal ||
		emphasis == StageMessageAttention ||
		emphasis == StageMessageUrgent
}

func validDisplayGroupKey(key string) bool {
	if key == "" || len(key) > 100 {
		return false
	}
	for _, character := range key {
		if character >= 'a' && character <= 'z' ||
			character >= 'A' && character <= 'Z' ||
			character >= '0' && character <= '9' ||
			character == '-' || character == '_' || character == ':' {
			continue
		}
		return false
	}
	return true
}

func canOperateDisplayGroup(ctx context.Context, eventID int, key string) bool {
	identity, ok := viewer.FromContext(ctx)
	return ok && authz.InScope(identity, authz.DisplayGroups(eventID, []string{key}))
}

func viewerAccountID(ctx context.Context) int {
	identity, _ := viewer.FromContext(ctx)
	return identity.AccountID
}

func assignmentInDisplayGroup(
	assignment *ent.DisplayAssignment,
	key string,
) bool {
	return assignmentInDisplayGroupValue(
		DisplayAssignment{
			DisplayID: assignment.DisplayID, EventID: assignment.EventID,
			LocationID: assignment.LocationID, ViewKey: assignment.ViewKey,
			DisplayGroupKeys: assignment.DisplayGroupKeys,
		},
		key,
	)
}

func assignmentInDisplayGroupValue(assignment DisplayAssignment, key string) bool {
	if key == "crew" && assignment.ViewKey == "stage-timer" {
		return true
	}
	if key == "public" && assignment.ViewKey != "stage-timer" {
		return true
	}
	return slices.Contains(assignment.DisplayGroupKeys, key)
}

func displayOverride(found *ent.DisplayOverride) DisplayOverride {
	result := DisplayOverride{
		ID: found.ID, EventID: found.EventID, TargetGroupKey: found.TargetGroupKey,
		Target: DisplayOverrideTarget{
			Type: DisplayOverrideTargetType(found.TargetType.String()),
			ID:   found.TargetID,
		},
		Kind:         DisplayOverrideKind(found.Kind.String()),
		Presentation: DisplayOverridePresentation(found.Presentation.String()),
		Text:         found.Text,
		Emphasis:     StageMessageEmphasis(found.Emphasis.String()), PresetKey: found.PresetKey,
		UntilCleared: found.UntilCleared, Revision: found.Revision,
		CreatedByAccountID: found.CreatedByAccountID, CreatedAt: found.CreatedAt,
	}
	if result.Target.Type == DisplayOverrideTargetDisplayGroup {
		result.Target.Key = found.TargetGroupKey
	}
	if found.ExpiresAt != nil {
		result.ExpiresAt = *found.ExpiresAt
	}
	if found.ClearedAt != nil {
		result.ClearedAt = *found.ClearedAt
	}
	return result
}
