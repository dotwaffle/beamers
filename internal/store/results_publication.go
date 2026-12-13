package store

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/dotwaffle/beamers/ent"
	"github.com/dotwaffle/beamers/ent/competitionentry"
	"github.com/dotwaffle/beamers/ent/event"
	"github.com/dotwaffle/beamers/ent/eventawardsdraft"
	"github.com/dotwaffle/beamers/ent/releasedprofileentry"
	"github.com/dotwaffle/beamers/ent/resultspublication"
	"github.com/dotwaffle/beamers/ent/session"
	"github.com/dotwaffle/beamers/ent/sessionpublishedversion"
	"github.com/dotwaffle/beamers/internal/prizegivingvalue"
)

var (
	// ErrResultsPublicationRevision means a release scope advanced after observation.
	ErrResultsPublicationRevision = errors.New("results publication revision conflict")
	// ErrResultsPublicationTransition means an append would retract or rewrite public truth.
	ErrResultsPublicationTransition = errors.New("invalid Results Publication transition")
)

// ResultsPublicationScope identifies one independently released result set.
type ResultsPublicationScope string

const (
	// ResultsPublicationPrizegiving identifies one Ceremony release scope.
	ResultsPublicationPrizegiving ResultsPublicationScope = "Prizegiving"
	// ResultsPublicationStandalone identifies one unassigned Competition scope.
	ResultsPublicationStandalone ResultsPublicationScope = "Standalone"
	// ResultsPublicationEventAwards identifies one standalone Event Awards scope.
	ResultsPublicationEventAwards ResultsPublicationScope = "EventAwards"
	// ResultsPublicationEvent identifies one canonical Event aggregate.
	ResultsPublicationEvent ResultsPublicationScope = "Event"
)

// ResultsPublicationPolicy selects the release trigger for one scope.
type ResultsPublicationPolicy = prizegivingvalue.ReleasePolicy

const (
	// ResultsPublicationAllAtCue releases a locked set atomically at its cue.
	ResultsPublicationAllAtCue = prizegivingvalue.ReleaseAllAtCue
	// ResultsPublicationProgressive releases completed Result Items.
	ResultsPublicationProgressive = prizegivingvalue.ReleaseProgressiveOnReveal
	// ResultsPublicationAtCeremonyEnd releases a resolved set at completion.
	ResultsPublicationAtCeremonyEnd = prizegivingvalue.ReleaseAtCeremonyEnd
	// ResultsPublicationStandalonePolicy releases one unassigned Competition.
	ResultsPublicationStandalonePolicy = prizegivingvalue.ReleaseStandalone
)

// ResultsPublicationStatus describes a scope's current public state.
type ResultsPublicationStatus string

const (
	// ResultsPublicationPartial contains a released subset.
	ResultsPublicationPartial ResultsPublicationStatus = "Partial"
	// ResultsPublicationFinal contains the complete scope.
	ResultsPublicationFinal ResultsPublicationStatus = "Final"
)

// ResultsPublication is one immutable release-manifest revision.
type ResultsPublication struct {
	EventID                   int
	Scope                     ResultsPublicationScope
	ScopeSessionID            int
	Revision                  int
	Policy                    ResultsPublicationPolicy
	Status                    ResultsPublicationStatus
	Items                     []PrizegivingResultItemRef
	Lock                      PrizegivingPreflightLock
	Template                  PrizegivingResultsTextTemplate
	RenderedHTML              string
	RenderedText              string
	RenderedJSON              string
	ResultsCorrectionRevision int
	CreatedByAccountID        int
	CreatedAt                 time.Time
}

// ResultsPublicationRenderSource contains exact facts resolved for rendering.
type ResultsPublicationRenderSource struct {
	EventID          int                                   `json:"event_id"`
	EventSlug        string                                `json:"event_slug"`
	EventName        string                                `json:"event_name"`
	EventLocale      string                                `json:"event_locale"`
	ContentLanguage  string                                `json:"content_language"`
	Competitions     []ResultsPublicationCompetitionSource `json:"competitions"`
	EventAwards      []EventAward                          `json:"event_awards"`
	RecipientEntries []CompetitionEntry                    `json:"recipient_entries"`
}

// EventResultsAggregateState contains the frozen inputs for one Event revision.
type EventResultsAggregateState struct {
	Competitions []PrizegivingCompetitionOrderState
	EventAwards  []EventAward
	Publications []ResultsPublication
}

// ResultsPublicationCompetitionSource is one locked Competition and its public facts.
type ResultsPublicationCompetitionSource struct {
	Title   string                  `json:"title"`
	Draft   CompetitionResultsDraft `json:"draft"`
	Entries []CompetitionEntry      `json:"entries"`
}

// AppendResultsPublicationParams contains one complete immutable manifest.
type AppendResultsPublicationParams struct {
	EventID                   int
	Scope                     ResultsPublicationScope
	ScopeSessionID            int
	ExpectedRevision          int
	Policy                    ResultsPublicationPolicy
	Status                    ResultsPublicationStatus
	Items                     []PrizegivingResultItemRef
	Lock                      PrizegivingPreflightLock
	Template                  PrizegivingResultsTextTemplate
	RenderedHTML              string
	RenderedText              string
	RenderedJSON              string
	ResultsCorrectionRevision int
	CreatedByAccountID        int
	Now                       time.Time
}

// AppendResultsPublication appends one monotonic manifest revision.
func (transaction *CommandTx) AppendResultsPublication(
	ctx context.Context,
	params AppendResultsPublicationParams,
) (ResultsPublication, error) {
	if err := requireActor(ctx, "CommandTx.AppendResultsPublication"); err != nil {
		return ResultsPublication{}, err
	}

	current, found, err := loadResultsPublication(
		ctx,
		transaction.transaction.Client(),
		params.EventID,
		params.Scope,
		params.ScopeSessionID,
	)
	if err != nil {
		return ResultsPublication{}, err
	}
	if current.Revision != params.ExpectedRevision {
		return current, ErrResultsPublicationRevision
	}
	if found && !validResultsPublicationAppend(current, params) {
		return current, ErrResultsPublicationTransition
	}
	create := transaction.transaction.ResultsPublication.Create().
		SetEventID(params.EventID).
		SetScope(resultspublication.Scope(params.Scope)).
		SetScopeSessionID(params.ScopeSessionID).
		SetRevision(params.ExpectedRevision + 1).
		SetReleasePolicy(resultspublication.ReleasePolicy(params.Policy)).
		SetStatus(resultspublication.Status(params.Status)).
		SetItems(prizegivingItemRefValues(params.Items)).
		SetPrizegivingLock(prizegivingLockValue(params.Lock)).
		SetResultsTextTemplate(prizegivingTemplateValue(params.Template)).
		SetRenderedHTML(params.RenderedHTML).
		SetRenderedText(params.RenderedText).
		SetRenderedJSON(params.RenderedJSON).
		SetCreatedAt(params.Now)
	if params.ResultsCorrectionRevision > 0 {
		create.SetResultsCorrectionRevision(params.ResultsCorrectionRevision)
	}
	if params.CreatedByAccountID > 0 {
		create.SetCreatedByAccountID(params.CreatedByAccountID)
	}
	created, err := create.Save(ctx)
	if err != nil {
		if ent.IsConstraintError(err) {
			return ResultsPublication{}, ErrResultsPublicationRevision
		}
		return ResultsPublication{}, opaqueError("append Results Publication", err)
	}
	if err := upsertReleasedProfileEntries(
		ctx,
		transaction.transaction.Client(),
		params.RenderedJSON,
	); err != nil {
		return ResultsPublication{}, err
	}
	return resultsPublication(created), nil
}

func upsertReleasedProfileEntries(
	ctx context.Context,
	client *ent.Client,
	renderedJSON string,
) error {
	if renderedJSON == "" {
		return nil
	}
	released, err := decodeReleasedProfileEntries(renderedJSON)
	if err != nil {
		return err
	}
	for _, entry := range released {
		found, queryErr := client.ReleasedProfileEntry.Query().
			Where(releasedprofileentry.EntryIDEQ(entry.ID)).
			Only(ctx)
		switch {
		case ent.IsNotFound(queryErr):
			_, err = client.ReleasedProfileEntry.Create().
				SetEntryID(entry.ID).
				SetName(entry.Name).
				Save(ctx)
		case queryErr != nil:
			err = queryErr
		default:
			_, err = found.Update().SetName(entry.Name).Save(ctx)
		}
		if err != nil {
			return opaqueError("record released Profile Entry", err)
		}
	}
	return nil
}

func decodeReleasedProfileEntries(renderedJSON string) (map[int]ProfileEntry, error) {
	var model struct {
		Items []struct {
			Competition *struct {
				Placed       []ProfileEntry `json:"placed"`
				Unplaced     []ProfileEntry `json:"unplaced"`
				Disqualified []ProfileEntry `json:"disqualified"`
			} `json:"competition"`
		} `json:"items"`
	}
	if err := json.Unmarshal([]byte(renderedJSON), &model); err != nil {
		return nil, opaqueError("decode released Results", err)
	}
	released := make(map[int]ProfileEntry)
	for _, item := range model.Items {
		if item.Competition == nil {
			continue
		}
		for _, entries := range [][]ProfileEntry{
			item.Competition.Placed,
			item.Competition.Unplaced,
			item.Competition.Disqualified,
		} {
			for _, entry := range entries {
				released[entry.ID] = entry
			}
		}
	}
	return released, nil
}

// LoadResultsPublicationRenderSource resolves one lock inside the release transaction.
func (transaction *CommandTx) LoadResultsPublicationRenderSource(
	ctx context.Context,
	eventID int,
	lock PrizegivingPreflightLock,
) (ResultsPublicationRenderSource, error) {
	if err := requireActor(ctx, "CommandTx.LoadResultsPublicationRenderSource"); err != nil {
		return ResultsPublicationRenderSource{}, err
	}

	return loadResultsPublicationRenderSource(
		ctx,
		transaction.transaction.Client(),
		eventID,
		lock,
	)
}

// LoadResultsPublicationRenderSource resolves one lock for side-effect-free Preview.
func (installation *SQLite) LoadResultsPublicationRenderSource(
	ctx context.Context,
	eventID int,
	lock PrizegivingPreflightLock,
) (ResultsPublicationRenderSource, error) {
	if err := requireActor(ctx, "SQLite.LoadResultsPublicationRenderSource"); err != nil {
		return ResultsPublicationRenderSource{}, err
	}

	return loadResultsPublicationRenderSource(
		ctx,
		installation.client,
		eventID,
		lock,
	)
}

func loadResultsPublicationRenderSource(
	ctx context.Context,
	client *ent.Client,
	eventID int,
	lock PrizegivingPreflightLock,
) (ResultsPublicationRenderSource, error) {
	if len(lock.RenderSource) != 0 {
		var frozen ResultsPublicationRenderSource
		if json.Unmarshal(lock.RenderSource, &frozen) != nil {
			return ResultsPublicationRenderSource{}, ErrResultsPublicationTransition
		}
		if frozen.EventID > 0 && frozen.EventID != eventID {
			return ResultsPublicationRenderSource{}, ErrResultsPublicationTransition
		}
		if frozen.EventID <= 0 || strings.TrimSpace(frozen.EventSlug) == "" {
			foundEvent, err := client.Event.Query().
				Where(event.IDEQ(eventID)).
				Only(ctx)
			if err != nil {
				return ResultsPublicationRenderSource{},
					opaqueError("load Results Publication Event", err)
			}
			if frozen.EventID <= 0 {
				frozen.EventID = foundEvent.ID
			}
			if strings.TrimSpace(frozen.EventSlug) == "" {
				frozen.EventSlug = foundEvent.PublicSlug
			}
		}
		return frozen, nil
	}
	foundEvent, err := client.Event.Query().
		Where(event.IDEQ(eventID)).
		Only(ctx)
	if err != nil {
		return ResultsPublicationRenderSource{}, opaqueError("load Results Publication Event", err)
	}
	source := ResultsPublicationRenderSource{
		EventID:         foundEvent.ID,
		EventSlug:       foundEvent.PublicSlug,
		EventName:       foundEvent.Name,
		EventLocale:     foundEvent.EventLocale,
		ContentLanguage: foundEvent.ContentLanguage,
		Competitions:    make([]ResultsPublicationCompetitionSource, 0, len(lock.CompetitionSources)),
	}
	for _, locked := range lock.CompetitionSources {
		draft, loadErr := loadCompetitionResultsDraftByID(
			ctx,
			client,
			locked.DraftID,
		)
		if loadErr != nil {
			return ResultsPublicationRenderSource{}, loadErr
		}
		if draft.EventID != eventID ||
			draft.SessionID != locked.SessionID ||
			draft.Revision != locked.DraftRevision ||
			draft.Disposition != locked.Disposition {
			return ResultsPublicationRenderSource{}, ErrResultsPublicationTransition
		}
		competition, loadErr := client.Session.Query().
			Where(session.IDEQ(locked.SessionID), session.EventIDEQ(eventID)).
			Only(ctx)
		if loadErr != nil {
			return ResultsPublicationRenderSource{}, opaqueError(
				"load Results Publication Competition",
				loadErr,
			)
		}
		version, loadErr := competition.QueryPublishedVersions().
			Order(ent.Desc(sessionpublishedversion.FieldPublishedRevision)).
			First(ctx)
		if loadErr != nil || version.Type != sessionpublishedversion.TypeCompetition {
			return ResultsPublicationRenderSource{}, ErrResultsPublicationTransition
		}
		foundEntries, loadErr := client.CompetitionEntry.Query().
			Where(
				competitionentry.EventIDEQ(eventID),
				competitionentry.CompetitionSessionIDEQ(locked.SessionID),
			).
			Order(
				ent.Asc(competitionentry.FieldCreatedAt),
				ent.Asc(competitionentry.FieldID),
			).
			All(ctx)
		if loadErr != nil {
			return ResultsPublicationRenderSource{}, opaqueError(
				"load Results Publication Entries",
				loadErr,
			)
		}
		entries := make([]CompetitionEntry, 0, len(foundEntries))
		for _, found := range foundEntries {
			entries = append(entries, competitionEntry(found))
		}
		source.Competitions = append(source.Competitions, ResultsPublicationCompetitionSource{
			Title: version.Title, Draft: draft, Entries: entries,
		})
	}
	if lock.EventAwardsDraftRevision == 0 {
		return source, nil
	}
	foundAwards, err := client.EventAwardsDraft.Query().
		Where(
			eventawardsdraft.EventIDEQ(eventID),
			eventawardsdraft.RevisionEQ(lock.EventAwardsDraftRevision),
		).
		Only(ctx)
	if err != nil {
		return ResultsPublicationRenderSource{}, opaqueError(
			"load Results Publication Event Awards",
			err,
		)
	}
	source.EventAwards = slices.Clone(eventAwardsDraft(foundAwards).Awards)
	recipientIDs := eventAwardRecipientEntryIDs(source.EventAwards)
	if len(recipientIDs) == 0 {
		return source, nil
	}
	foundRecipients, err := client.CompetitionEntry.Query().
		Where(
			competitionentry.EventIDEQ(eventID),
			competitionentry.IDIn(recipientIDs...),
		).
		All(ctx)
	if err != nil {
		return ResultsPublicationRenderSource{}, opaqueError(
			"load Results Publication Award recipients",
			err,
		)
	}
	if len(foundRecipients) != len(recipientIDs) {
		return ResultsPublicationRenderSource{}, ErrResultsPublicationTransition
	}
	source.RecipientEntries = make([]CompetitionEntry, 0, len(foundRecipients))
	for _, found := range foundRecipients {
		source.RecipientEntries = append(source.RecipientEntries, competitionEntry(found))
	}
	return source, nil
}

// LoadResultsPublication returns the latest manifest or zero before first release.
func (installation *SQLite) LoadResultsPublication(
	ctx context.Context,
	eventID int,
	scope ResultsPublicationScope,
	scopeSessionID int,
) (ResultsPublication, error) {
	if err := requireActor(ctx, "SQLite.LoadResultsPublication"); err != nil {
		return ResultsPublication{}, err
	}

	found, _, err := loadResultsPublication(
		ctx,
		installation.client,
		eventID,
		scope,
		scopeSessionID,
	)
	return found, err
}

// LoadResultsPublicationRevision returns one immutable historical publication.
func (installation *SQLite) LoadResultsPublicationRevision(
	ctx context.Context,
	eventID int,
	scope ResultsPublicationScope,
	scopeSessionID, revision int,
) (ResultsPublication, bool, error) {
	if err := requireActor(ctx, "SQLite.LoadResultsPublicationRevision"); err != nil {
		return ResultsPublication{}, false, err
	}

	found, err := installation.client.ResultsPublication.Query().
		Where(
			resultspublication.EventIDEQ(eventID),
			resultspublication.ScopeEQ(resultspublication.Scope(scope)),
			resultspublication.ScopeSessionIDEQ(scopeSessionID),
			resultspublication.RevisionEQ(revision),
		).
		Only(ctx)
	if ent.IsNotFound(err) {
		return ResultsPublication{}, false, nil
	}
	if err != nil {
		return ResultsPublication{}, false, opaqueError(
			"load Results Publication revision",
			err,
		)
	}
	return resultsPublication(found), true, nil
}

// ListResultsPublicationHistory returns every immutable scope revision.
func (installation *SQLite) ListResultsPublicationHistory(
	ctx context.Context,
	eventID int,
	scope ResultsPublicationScope,
	scopeSessionID int,
) ([]ResultsPublication, error) {
	if err := requireActor(ctx, "SQLite.ListResultsPublicationHistory"); err != nil {
		return []ResultsPublication(nil), err
	}

	found, err := installation.client.ResultsPublication.Query().
		Where(
			resultspublication.EventIDEQ(eventID),
			resultspublication.ScopeEQ(resultspublication.Scope(scope)),
			resultspublication.ScopeSessionIDEQ(scopeSessionID),
		).
		Order(ent.Asc(resultspublication.FieldRevision)).
		All(ctx)
	if err != nil {
		return nil, opaqueError("list Results Publication history", err)
	}
	result := make([]ResultsPublication, 0, len(found))
	for _, publication := range found {
		result = append(result, resultsPublication(publication))
	}
	return result, nil
}

// LoadResultsPublication returns the latest manifest inside a command transaction.
func (transaction *CommandTx) LoadResultsPublication(
	ctx context.Context,
	eventID int,
	scope ResultsPublicationScope,
	scopeSessionID int,
) (ResultsPublication, error) {
	if err := requireActor(ctx, "CommandTx.LoadResultsPublication"); err != nil {
		return ResultsPublication{}, err
	}

	found, _, err := loadResultsPublication(
		ctx,
		transaction.transaction.Client(),
		eventID,
		scope,
		scopeSessionID,
	)
	return found, err
}

// LoadEventResultsAggregateState loads current Event order and scoped releases.
func (transaction *CommandTx) LoadEventResultsAggregateState(
	ctx context.Context,
	eventID int,
) (EventResultsAggregateState, error) {
	if err := requireActor(ctx, "CommandTx.LoadEventResultsAggregateState"); err != nil {
		return EventResultsAggregateState{}, err
	}

	client := transaction.transaction.Client()
	sessions, err := client.Session.Query().
		Where(session.EventIDEQ(eventID)).
		All(ctx)
	if err != nil {
		return EventResultsAggregateState{}, opaqueError(
			"load Event Results sessions",
			err,
		)
	}
	state := EventResultsAggregateState{}
	for _, found := range sessions {
		version, versionErr := found.QueryPublishedVersions().
			Order(ent.Desc(sessionpublishedversion.FieldPublishedRevision)).
			First(ctx)
		if ent.IsNotFound(versionErr) {
			continue
		}
		if versionErr != nil {
			return EventResultsAggregateState{}, opaqueError(
				"load Event Results session version",
				versionErr,
			)
		}
		if version.Type != sessionpublishedversion.TypeCompetition {
			continue
		}
		draft, draftErr := transaction.LoadCompetitionResultsDraft(
			ctx,
			eventID,
			found.ID,
		)
		if draftErr != nil {
			return EventResultsAggregateState{}, draftErr
		}
		state.Competitions = append(
			state.Competitions,
			PrizegivingCompetitionOrderState{
				SessionID: found.ID, PlannedStart: version.PlannedStart, Draft: draft,
			},
		)
	}
	awards, err := transaction.LoadEventAwardsDraft(ctx, eventID)
	if err != nil {
		return EventResultsAggregateState{}, err
	}
	state.EventAwards = slices.Clone(awards.Awards)
	foundPublications, err := client.ResultsPublication.Query().
		Where(resultspublication.EventIDEQ(eventID)).
		Order(
			ent.Asc(resultspublication.FieldScope),
			ent.Asc(resultspublication.FieldScopeSessionID),
			ent.Desc(resultspublication.FieldRevision),
		).
		All(ctx)
	if err != nil {
		return EventResultsAggregateState{}, opaqueError(
			"load scoped Results Publications",
			err,
		)
	}
	type scopeKey struct {
		scope     resultspublication.Scope
		sessionID int
	}
	seen := make(map[scopeKey]struct{})
	for _, found := range foundPublications {
		if found.Scope == resultspublication.ScopeEvent {
			continue
		}
		key := scopeKey{scope: found.Scope, sessionID: found.ScopeSessionID}
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		state.Publications = append(state.Publications, resultsPublication(found))
	}
	return state, nil
}

func loadResultsPublication(
	ctx context.Context,
	client *ent.Client,
	eventID int,
	scope ResultsPublicationScope,
	scopeSessionID int,
) (ResultsPublication, bool, error) {
	found, err := client.ResultsPublication.Query().
		Where(
			resultspublication.EventIDEQ(eventID),
			resultspublication.ScopeEQ(resultspublication.Scope(scope)),
			resultspublication.ScopeSessionIDEQ(scopeSessionID),
		).
		Order(ent.Desc(resultspublication.FieldRevision)).
		First(ctx)
	if ent.IsNotFound(err) {
		return ResultsPublication{}, false, nil
	}
	if err != nil {
		return ResultsPublication{}, false, opaqueError("load Results Publication", err)
	}
	return resultsPublication(found), true, nil
}

func validResultsPublicationAppend(
	current ResultsPublication,
	params AppendResultsPublicationParams,
) bool {
	if params.Scope == ResultsPublicationEvent {
		return validEventResultsPublicationAppend(current, params)
	}
	if params.ResultsCorrectionRevision > 0 {
		return validResultsCorrectionPublicationAppend(current, params)
	}
	if current.Status == ResultsPublicationFinal ||
		current.Policy != params.Policy ||
		!sameResultsPublicationLock(current.Lock, params.Lock) {
		return false
	}
	// Compare the retained items by identity and ignore their positions.
	// The position of a released item is not part of its identity.
	nextItems := make(map[PrizegivingResultItemRef]struct{}, len(params.Items))
	for _, ref := range params.Items {
		ref.DisplayOrder = 0
		nextItems[ref] = struct{}{}
	}
	for _, ref := range current.Items {
		ref.DisplayOrder = 0
		if _, ok := nextItems[ref]; !ok {
			return false
		}
	}
	return true
}

func validEventResultsPublicationAppend(
	current ResultsPublication,
	params AppendResultsPublicationParams,
) bool {
	if current.Policy != params.Policy ||
		current.Status == ResultsPublicationFinal &&
			params.Status != ResultsPublicationFinal ||
		!resultsPublicationOrderPrefix(
			current.Lock.PublicationOrder,
			params.Lock.PublicationOrder,
		) {
		return false
	}
	next := make(map[PrizegivingResultItemRef]struct{}, len(params.Items))
	for _, ref := range params.Items {
		ref.DisplayOrder = 0
		if ref.Kind == prizegivingvalue.ItemNoPublicResults {
			ref.Kind = prizegivingvalue.ItemCompetitionResults
		}
		next[ref] = struct{}{}
	}
	for _, ref := range current.Items {
		ref.DisplayOrder = 0
		if ref.Kind == prizegivingvalue.ItemNoPublicResults {
			ref.Kind = prizegivingvalue.ItemCompetitionResults
		}
		if _, ok := next[ref]; !ok {
			return false
		}
	}
	return true
}

func resultsPublicationOrderPrefix(
	current, next []PrizegivingResultItemRef,
) bool {
	if len(current) > len(next) {
		return false
	}
	return reflect.DeepEqual(current, next[:len(current)])
}

func validResultsCorrectionPublicationAppend(
	current ResultsPublication,
	params AppendResultsPublicationParams,
) bool {
	if current.Revision == 0 ||
		current.Policy != params.Policy ||
		current.Status != params.Status ||
		len(current.Lock.RenderSource) == 0 ||
		!reflect.DeepEqual(current.Lock.RenderSource, params.Lock.RenderSource) ||
		!samePrizegivingItemIdentitySet(current.Items, params.Items) ||
		!samePrizegivingItemIdentitySet(
			current.Lock.PublicationOrder,
			params.Lock.PublicationOrder,
		) ||
		!resultsPublicationItemsWithinLock(
			params.Items,
			params.Lock.PublicationOrder,
		) {
		return false
	}
	return true
}

func resultsPublicationItemsWithinLock(
	items, locked []PrizegivingResultItemRef,
) bool {
	type identity struct {
		Kind                 prizegivingvalue.ItemKind
		CompetitionSessionID int
		AwardKey             string
	}
	lockedIdentities := make(map[identity]struct{}, len(locked))
	for _, ref := range locked {
		lockedIdentities[identity{
			Kind: ref.Kind, CompetitionSessionID: ref.CompetitionSessionID,
			AwardKey: ref.AwardKey,
		}] = struct{}{}
	}
	for _, ref := range items {
		if _, ok := lockedIdentities[identity{
			Kind: ref.Kind, CompetitionSessionID: ref.CompetitionSessionID,
			AwardKey: ref.AwardKey,
		}]; !ok {
			return false
		}
	}
	return true
}

func samePrizegivingItemIdentitySet(
	current, next []PrizegivingResultItemRef,
) bool {
	if len(current) != len(next) {
		return false
	}
	type identity struct {
		Kind                 prizegivingvalue.ItemKind
		CompetitionSessionID int
		AwardKey             string
	}
	counts := make(map[identity]int, len(current))
	for _, ref := range current {
		counts[identity{
			Kind: ref.Kind, CompetitionSessionID: ref.CompetitionSessionID,
			AwardKey: ref.AwardKey,
		}]++
	}
	for _, ref := range next {
		key := identity{
			Kind: ref.Kind, CompetitionSessionID: ref.CompetitionSessionID,
			AwardKey: ref.AwardKey,
		}
		counts[key]--
		if counts[key] < 0 {
			return false
		}
	}
	return true
}

func sameResultsPublicationLock(
	current, next PrizegivingPreflightLock,
) bool {
	if len(current.RenderSource) == 0 {
		next.RenderSource = nil
	}
	return reflect.DeepEqual(current, next)
}

func resultsPublication(found *ent.ResultsPublication) ResultsPublication {
	result := ResultsPublication{
		EventID:                   found.EventID,
		Scope:                     ResultsPublicationScope(found.Scope),
		ScopeSessionID:            found.ScopeSessionID,
		Revision:                  found.Revision,
		Policy:                    ResultsPublicationPolicy(found.ReleasePolicy),
		Status:                    ResultsPublicationStatus(found.Status),
		Items:                     prizegivingItemRefs(found.Items),
		Lock:                      prizegivingLock(found.PrizegivingLock),
		Template:                  prizegivingTemplate(found.ResultsTextTemplate),
		RenderedHTML:              found.RenderedHTML,
		RenderedText:              found.RenderedText,
		RenderedJSON:              found.RenderedJSON,
		ResultsCorrectionRevision: found.ResultsCorrectionRevision,
		CreatedAt:                 found.CreatedAt,
	}
	if found.CreatedByAccountID != nil {
		result.CreatedByAccountID = *found.CreatedByAccountID
	}
	return result
}
