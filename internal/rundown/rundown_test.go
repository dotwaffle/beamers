package rundown_test

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	_ "github.com/dotwaffle/beamers/ent/runtime"
	"github.com/dotwaffle/beamers/internal/auth"
	"github.com/dotwaffle/beamers/internal/events"
	"github.com/dotwaffle/beamers/internal/rundown"
	"github.com/dotwaffle/beamers/internal/store"
	"github.com/dotwaffle/beamers/internal/systemactor"
	"github.com/dotwaffle/beamers/internal/viewer"
)

func TestEditDraftCreatesMinimalRundownAtomically(t *testing.T) {
	storage, actor, eventID := openRundownTest(t)
	commands, err := rundown.NewCommands(storage, func() time.Time {
		return time.Date(2026, 8, 1, 12, 0, 0, 0, time.UTC)
	}, nil, nil)
	if err != nil {
		t.Fatalf("create Rundown Commands: %v", err)
	}
	plannedStart := time.Date(2026, 8, 21, 8, 0, 0, 0, time.UTC)
	input := rundown.EditDraftInput{
		EventID:               eventID,
		CommandID:             "draft-minimal-1",
		ExpectedDraftRevision: 0,
		Locations:             []rundown.LocationDraftInput{{Ref: "main", Name: "Main Hall"}},
		Lanes: []rundown.LaneDraftInput{{
			Ref: "main-lane", Name: "Main Lane", Location: rundown.TargetRef{Ref: "main"},
		}},
		Tracks: []rundown.TrackDraftInput{{Ref: "systems", Name: "Systems"}},
		Sessions: []rundown.SessionDraftInput{{
			Ref: "opening", Title: "Opening Session", Type: rundown.SessionCeremony,
			AudienceVisibility: rundown.AudiencePublic,
			PlannedStart:       plannedStart, PlannedEnd: plannedStart.Add(time.Hour),
			TimingPolicy: rundown.TimingFixedEnd, MinimumDuration: 30 * time.Minute,
			StartBoundary: rundown.BoundaryHard, EndBoundary: rundown.BoundarySoft,
			Lanes:     []rundown.TargetRef{{Ref: "main-lane"}},
			Locations: []rundown.TargetRef{{Ref: "main"}},
			Tracks:    []rundown.TargetRef{{Ref: "systems"}},
		}},
	}

	created, err := commands.EditDraft(t.Context(), actor, input)
	if err != nil {
		t.Fatalf("Edit Draft: %v", err)
	}
	if created.DraftRevision != 1 || len(created.Changes) != 4 {
		t.Fatalf("Edit Draft result = %+v, want revision 1 and four changes", created)
	}
	for _, change := range created.Changes {
		if change.ID <= 0 || change.TargetID <= 0 {
			t.Errorf("Draft Change = %+v, want durable identities", change)
		}
	}

	revokedActor := actor
	revokedActor.EventRoles = nil
	replayed, err := commands.EditDraft(t.Context(), revokedActor, input)
	if err != nil {
		t.Fatalf("retry Edit Draft: %v", err)
	}
	if replayed.DraftRevision != created.DraftRevision || len(replayed.Changes) != len(created.Changes) {
		t.Fatalf("replayed result = %+v, want %+v", replayed, created)
	}
}

func TestEditDraftRejectionIsAtomicAndReplayable(t *testing.T) {
	storage, actor, eventID := openRundownTest(t)
	commands, err := rundown.NewCommands(storage, time.Now, nil, nil)
	if err != nil {
		t.Fatalf("create Rundown Commands: %v", err)
	}
	invalid := rundown.EditDraftInput{
		EventID: eventID, CommandID: "invalid-draft", ExpectedDraftRevision: 0,
		Sessions: []rundown.SessionDraftInput{{Ref: "orphan", Title: "Orphan"}},
	}
	if _, commandErr := commands.EditDraft(t.Context(), actor, invalid); commandErr == nil {
		t.Fatal("invalid Edit Draft succeeded")
	}
	revokedActor := actor
	revokedActor.EventRoles = nil
	if _, commandErr := commands.EditDraft(t.Context(), revokedActor, invalid); commandErr == nil {
		t.Fatal("exact rejected retry succeeded")
	} else {
		var validation *rundown.ValidationError
		if !errors.As(commandErr, &validation) {
			t.Fatalf("exact rejected retry error = %v, want ValidationError", commandErr)
		}
	}
	conflict := invalid
	conflict.Sessions = nil
	conflict.Locations = []rundown.LocationDraftInput{{Ref: "main", Name: "Main Hall"}}
	if _, commandErr := commands.EditDraft(t.Context(), actor, conflict); !errors.Is(commandErr, rundown.ErrCommandConflict) {
		t.Fatalf("conflicting Command ID error = %v, want %v", commandErr, rundown.ErrCommandConflict)
	}
	invalidReference := rundown.EditDraftInput{
		EventID: eventID, CommandID: "invalid-reference", ExpectedDraftRevision: 0,
		Lanes: []rundown.LaneDraftInput{{
			Ref: "missing-location-lane", Name: "Missing Location Lane",
			Location: rundown.TargetRef{ID: 999999},
		}},
	}
	if _, commandErr := commands.EditDraft(t.Context(), actor, invalidReference); commandErr == nil {
		t.Fatal("Edit Draft with unknown stable reference succeeded")
	} else {
		var validation *rundown.ValidationError
		if !errors.As(commandErr, &validation) || validation.Field != "references" {
			t.Fatalf("unknown stable reference error = %v, want references ValidationError", commandErr)
		}
	}
	conflict.CommandID = "valid-after-rejection"
	created, err := commands.EditDraft(t.Context(), actor, conflict)
	if err != nil {
		t.Fatalf("valid Edit Draft after rejection: %v", err)
	}
	if created.DraftRevision != 1 {
		t.Fatalf("Draft revision = %d, want 1 after atomic rejection", created.DraftRevision)
	}
	stale := rundown.EditDraftInput{
		EventID: eventID, CommandID: "stale-draft", ExpectedDraftRevision: 0,
		Locations: []rundown.LocationDraftInput{{Ref: "late", Name: "Late Hall"}},
	}
	if _, commandErr := commands.EditDraft(t.Context(), actor, stale); !errors.Is(commandErr, rundown.ErrDraftRevisionConflict) {
		t.Fatalf("stale Edit Draft error = %v, want %v", commandErr, rundown.ErrDraftRevisionConflict)
	}
	if _, replayErr := commands.EditDraft(t.Context(), revokedActor, stale); !errors.Is(replayErr, rundown.ErrDraftRevisionConflict) {
		t.Fatalf("stale Edit Draft retry error = %v, want %v", replayErr, rundown.ErrDraftRevisionConflict)
	}
}

func TestPublishClosesDependenciesAndExposesCrewRundown(t *testing.T) {
	storage, actor, eventID := openRundownTest(t)
	now := func() time.Time { return time.Date(2026, 8, 1, 12, 0, 0, 0, time.UTC) }
	commands, err := rundown.NewCommands(storage, now, nil, nil)
	if err != nil {
		t.Fatalf("create Rundown Commands: %v", err)
	}
	queries, err := rundown.NewQueries(storage, nil)
	if err != nil {
		t.Fatalf("create Rundown Queries: %v", err)
	}
	plannedStart := time.Date(2026, 8, 21, 8, 0, 0, 0, time.UTC)
	edited, err := commands.EditDraft(t.Context(), actor, rundown.EditDraftInput{
		EventID: eventID, CommandID: "draft-for-publish", ExpectedDraftRevision: 0,
		Locations: []rundown.LocationDraftInput{{Ref: "main", Name: "Main Hall"}},
		Lanes: []rundown.LaneDraftInput{{
			Ref: "main-lane", Name: "Main Lane", Location: rundown.TargetRef{Ref: "main"},
		}},
		Tracks: []rundown.TrackDraftInput{{Ref: "systems", Name: "Systems"}},
		Sessions: []rundown.SessionDraftInput{{
			Ref: "opening", Title: "Opening Session", Type: rundown.SessionCeremony,
			AudienceVisibility: rundown.AudiencePublic,
			PlannedStart:       plannedStart, PlannedEnd: plannedStart.Add(time.Hour),
			TimingPolicy: rundown.TimingFixedEnd, MinimumDuration: 30 * time.Minute,
			StartBoundary: rundown.BoundaryHard, EndBoundary: rundown.BoundarySoft,
			Lanes:     []rundown.TargetRef{{Ref: "main-lane"}},
			Locations: []rundown.TargetRef{{Ref: "main"}},
			Tracks:    []rundown.TargetRef{{Ref: "systems"}},
		}},
	})
	if err != nil {
		t.Fatalf("Edit Draft: %v", err)
	}
	sessionChangeID := edited.Changes[len(edited.Changes)-1].ID
	preview, err := queries.PublishPreview(t.Context(), actor, rundown.PublishPreviewInput{
		EventID: eventID, ChangeIDs: []int{sessionChangeID},
	})
	if err != nil {
		t.Fatalf("Publish Preview: %v", err)
	}
	if len(preview.ChangeIDs) != 4 || len(preview.AutoIncludedChangeIDs) != 3 {
		t.Fatalf("Publish Preview = %+v, want four changes with three auto-included dependencies", preview)
	}
	published, err := commands.Publish(t.Context(), actor, rundown.PublishInput{
		EventID:   eventID,
		CommandID: "publish-minimal-1",
		Confirmation: rundown.PublishConfirmation{
			DraftRevision: preview.DraftRevision, PublishedRevision: preview.PublishedRevision,
			ChangeIDs: preview.ChangeIDs, Fingerprint: preview.Fingerprint,
		},
	})
	if err != nil {
		t.Fatalf("Publish: %v", err)
	}
	if published.PublishedRevision != 1 || len(published.ChangeIDs) != 4 {
		t.Fatalf("Publish result = %+v, want Published revision 1 and four changes", published)
	}
	crew, err := queries.CrewRundown(t.Context(), actor, eventID)
	if err != nil {
		t.Fatalf("Crew Rundown: %v", err)
	}
	if crew.PublishedRevision != 1 || len(crew.Locations) != 1 || len(crew.Lanes) != 1 ||
		len(crew.Tracks) != 1 || len(crew.Sessions) != 1 {
		t.Fatalf("Crew Rundown = %+v, want one complete Published Session structure", crew)
	}
	if crew.Sessions[0].Title != "Opening Session" || crew.Sessions[0].Type != rundown.SessionCeremony {
		t.Fatalf("Published Session = %+v, want Opening Session Ceremony", crew.Sessions[0])
	}
}

func TestPublishRejectsStalePreviewAndLeavesSelectionEffective(t *testing.T) {
	storage, actor, eventID := openRundownTest(t)
	commands, err := rundown.NewCommands(storage, time.Now, nil, nil)
	if err != nil {
		t.Fatalf("create Rundown Commands: %v", err)
	}
	queries, err := rundown.NewQueries(storage, nil)
	if err != nil {
		t.Fatalf("create Rundown Queries: %v", err)
	}
	first, err := commands.EditDraft(t.Context(), actor, rundown.EditDraftInput{
		EventID: eventID, CommandID: "first-location", ExpectedDraftRevision: 0,
		Locations: []rundown.LocationDraftInput{{Ref: "first", Name: "First Hall"}},
	})
	if err != nil {
		t.Fatalf("first Edit Draft: %v", err)
	}
	preview, err := queries.PublishPreview(t.Context(), actor, rundown.PublishPreviewInput{
		EventID: eventID, ChangeIDs: []int{first.Changes[0].ID},
	})
	if err != nil {
		t.Fatalf("Publish Preview: %v", err)
	}
	if _, editErr := commands.EditDraft(t.Context(), actor, rundown.EditDraftInput{
		EventID: eventID, CommandID: "second-location", ExpectedDraftRevision: 1,
		Locations: []rundown.LocationDraftInput{{Ref: "second", Name: "Second Hall"}},
	}); editErr != nil {
		t.Fatalf("second Edit Draft: %v", editErr)
	}
	publishInput := rundown.PublishInput{
		EventID: eventID, CommandID: "stale-publish",
		Confirmation: rundown.PublishConfirmation{
			DraftRevision: preview.DraftRevision, PublishedRevision: preview.PublishedRevision,
			ChangeIDs: preview.ChangeIDs, Fingerprint: preview.Fingerprint,
		},
	}
	if _, publishErr := commands.Publish(t.Context(), actor, publishInput); !errors.Is(publishErr, rundown.ErrStalePreview) {
		t.Fatalf("stale Publish error = %v, want %v", publishErr, rundown.ErrStalePreview)
	}
	current, err := queries.PublishPreview(t.Context(), actor, rundown.PublishPreviewInput{EventID: eventID})
	if err != nil {
		t.Fatalf("current Publish Preview: %v", err)
	}
	if current.PublishedRevision != 0 || len(current.ChangeIDs) != 2 {
		t.Fatalf("current Publish Preview = %+v, want both changes still effective", current)
	}
}

func TestPublishLeavesUnselectedChangesInDraft(t *testing.T) {
	storage, actor, eventID := openRundownTest(t)
	commands, err := rundown.NewCommands(storage, time.Now, nil, nil)
	if err != nil {
		t.Fatalf("create Rundown Commands: %v", err)
	}
	queries, err := rundown.NewQueries(storage, nil)
	if err != nil {
		t.Fatalf("create Rundown Queries: %v", err)
	}
	edited, err := commands.EditDraft(t.Context(), actor, rundown.EditDraftInput{
		EventID: eventID, CommandID: "two-locations", ExpectedDraftRevision: 0,
		Locations: []rundown.LocationDraftInput{
			{Ref: "first", Name: "First Hall"}, {Ref: "second", Name: "Second Hall"},
		},
	})
	if err != nil {
		t.Fatalf("Edit Draft: %v", err)
	}
	preview, err := queries.PublishPreview(t.Context(), actor, rundown.PublishPreviewInput{
		EventID: eventID, ChangeIDs: []int{edited.Changes[0].ID},
	})
	if err != nil {
		t.Fatalf("Publish Preview: %v", err)
	}
	published, err := commands.Publish(t.Context(), actor, rundown.PublishInput{
		EventID: eventID, CommandID: "publish-first-location",
		Confirmation: rundown.PublishConfirmation{
			DraftRevision: preview.DraftRevision, PublishedRevision: preview.PublishedRevision,
			ChangeIDs: preview.ChangeIDs, Fingerprint: preview.Fingerprint,
		},
	})
	if err != nil {
		t.Fatalf("Publish: %v", err)
	}
	revokedActor := actor
	revokedActor.EventRoles = nil
	if replayed, replayErr := commands.Publish(t.Context(), revokedActor, rundown.PublishInput{
		EventID: eventID, CommandID: "publish-first-location",
		Confirmation: rundown.PublishConfirmation{
			DraftRevision: preview.DraftRevision, PublishedRevision: preview.PublishedRevision,
			ChangeIDs: preview.ChangeIDs, Fingerprint: preview.Fingerprint,
		},
	}); replayErr != nil || replayed.PublishedRevision != published.PublishedRevision {
		t.Fatalf("exact Publish retry after revoked authority = %+v, %v", replayed, replayErr)
	}
	crew, err := queries.CrewRundown(t.Context(), actor, eventID)
	if err != nil {
		t.Fatalf("Crew Rundown: %v", err)
	}
	if len(crew.Locations) != 1 || crew.Locations[0].Name != "First Hall" {
		t.Fatalf("Crew Locations = %+v, want only First Hall", crew.Locations)
	}
	remaining, err := queries.PublishPreview(t.Context(), actor, rundown.PublishPreviewInput{EventID: eventID})
	if err != nil {
		t.Fatalf("remaining Publish Preview: %v", err)
	}
	if len(remaining.ChangeIDs) != 1 || remaining.ChangeIDs[0] != edited.Changes[1].ID {
		t.Fatalf("remaining changes = %v, want [%d]", remaining.ChangeIDs, edited.Changes[1].ID)
	}
}

func TestPublishCreationUsesOnlySelectedLaterFacts(t *testing.T) {
	storage, actor, eventID := openRundownTest(t)
	commands, err := rundown.NewCommands(storage, time.Now, nil, nil)
	if err != nil {
		t.Fatalf("create Rundown Commands: %v", err)
	}
	queries, err := rundown.NewQueries(storage, nil)
	if err != nil {
		t.Fatalf("create Rundown Queries: %v", err)
	}
	created, err := commands.EditDraft(t.Context(), actor, rundown.EditDraftInput{
		EventID: eventID, CommandID: "create-two-unpublished", ExpectedDraftRevision: 0,
		Locations: []rundown.LocationDraftInput{{Ref: "selected", Name: "Selected Original"}, {Ref: "deferred", Name: "Deferred Original"}},
	})
	if err != nil {
		t.Fatalf("create unpublished Locations: %v", err)
	}
	updated, err := commands.EditDraft(t.Context(), actor, rundown.EditDraftInput{
		EventID: eventID, CommandID: "update-two-unpublished", ExpectedDraftRevision: created.DraftRevision,
		Locations: []rundown.LocationDraftInput{
			{ID: created.Changes[0].TargetID, Name: "Selected Updated", UpdateFields: []string{"name"}},
			{ID: created.Changes[1].TargetID, Name: "Deferred Updated", UpdateFields: []string{"name"}},
		},
	})
	if err != nil {
		t.Fatalf("update unpublished Locations: %v", err)
	}
	preview, err := queries.PublishPreview(t.Context(), actor, rundown.PublishPreviewInput{
		EventID: eventID, ChangeIDs: []int{updated.Changes[0].ID, created.Changes[1].ID},
	})
	if err != nil {
		t.Fatalf("preview mixed creation and fact selection: %v", err)
	}
	if _, err = commands.Publish(t.Context(), actor, rundown.PublishInput{
		EventID: eventID, CommandID: "publish-mixed-selection", Confirmation: rundown.PublishConfirmation{
			DraftRevision: preview.DraftRevision, PublishedRevision: preview.PublishedRevision,
			ChangeIDs: preview.ChangeIDs, Fingerprint: preview.Fingerprint,
		},
	}); err != nil {
		t.Fatalf("publish mixed selection: %v", err)
	}
	crew, err := queries.CrewRundown(t.Context(), actor, eventID)
	if err != nil {
		t.Fatalf("read mixed Published selection: %v", err)
	}
	if len(crew.Locations) != 2 || crew.Locations[0].Name != "Selected Updated" || crew.Locations[1].Name != "Deferred Original" {
		t.Fatalf("Published Locations = %+v, want selected update and deferred original", crew.Locations)
	}
	remaining, err := queries.PublishPreview(t.Context(), actor, rundown.PublishPreviewInput{EventID: eventID})
	if err != nil {
		t.Fatalf("preview remaining deferred fact: %v", err)
	}
	if len(remaining.ChangeIDs) != 1 || remaining.ChangeIDs[0] != updated.Changes[1].ID {
		t.Fatalf("remaining changes = %v, want deferred update %d", remaining.ChangeIDs, updated.Changes[1].ID)
	}
}

func TestDiscardReactivatesRemainingFactAndBaselineRevertIsNotSelectable(t *testing.T) {
	storage, actor, eventID := openRundownTest(t)
	commands, err := rundown.NewCommands(storage, time.Now, nil, nil)
	if err != nil {
		t.Fatalf("create Rundown Commands: %v", err)
	}
	queries, err := rundown.NewQueries(storage, nil)
	if err != nil {
		t.Fatalf("create Rundown Queries: %v", err)
	}
	created, err := commands.EditDraft(t.Context(), actor, rundown.EditDraftInput{
		EventID: eventID, CommandID: "history-create", ExpectedDraftRevision: 0,
		Locations: []rundown.LocationDraftInput{{Ref: "history", Name: "Published A"}},
	})
	if err != nil {
		t.Fatalf("create history Location: %v", err)
	}
	preview, err := queries.PublishPreview(t.Context(), actor, rundown.PublishPreviewInput{EventID: eventID, ChangeIDs: []int{created.Changes[0].ID}})
	if err != nil {
		t.Fatalf("preview history baseline: %v", err)
	}
	published, err := commands.Publish(t.Context(), actor, rundown.PublishInput{EventID: eventID, CommandID: "history-publish", Confirmation: rundown.PublishConfirmation{
		DraftRevision: preview.DraftRevision, PublishedRevision: preview.PublishedRevision, ChangeIDs: preview.ChangeIDs, Fingerprint: preview.Fingerprint,
	}})
	if err != nil {
		t.Fatalf("publish history baseline: %v", err)
	}
	locationID := created.Changes[0].TargetID
	changeB, err := commands.EditDraft(t.Context(), actor, rundown.EditDraftInput{EventID: eventID, CommandID: "history-b",
		ExpectedDraftRevision: published.DraftRevision, Locations: []rundown.LocationDraftInput{{ID: locationID, Name: "Draft B", UpdateFields: []string{"name"}}}})
	if err != nil {
		t.Fatalf("edit history B: %v", err)
	}
	changeC, err := commands.EditDraft(t.Context(), actor, rundown.EditDraftInput{EventID: eventID, CommandID: "history-c",
		ExpectedDraftRevision: changeB.DraftRevision, Locations: []rundown.LocationDraftInput{{ID: locationID, Name: "Draft C", UpdateFields: []string{"name"}}}})
	if err != nil {
		t.Fatalf("edit history C: %v", err)
	}
	discarded, err := commands.DiscardDraftChanges(t.Context(), actor, rundown.DraftHistoryInput{EventID: eventID,
		CommandID: "history-discard-c", ExpectedDraftRevision: changeC.DraftRevision, ChangeIDs: []int{changeC.Changes[0].ID}})
	if err != nil {
		t.Fatalf("discard history C: %v", err)
	}
	revoked := actor
	revoked.EventRoles = nil
	if retried, retryErr := commands.DiscardDraftChanges(t.Context(), revoked, rundown.DraftHistoryInput{EventID: eventID,
		CommandID: "history-discard-c", ExpectedDraftRevision: changeC.DraftRevision, ChangeIDs: []int{changeC.Changes[0].ID}}); retryErr != nil || retried.DraftRevision != discarded.DraftRevision {
		t.Fatalf("exact Discard retry after revoked authority = %+v, %v", retried, retryErr)
	}
	if _, conflictErr := commands.DiscardDraftChanges(t.Context(), actor, rundown.DraftHistoryInput{EventID: eventID,
		CommandID: "history-discard-c", ExpectedDraftRevision: discarded.DraftRevision, ChangeIDs: []int{changeB.Changes[0].ID}}); !errors.Is(conflictErr, rundown.ErrCommandConflict) {
		t.Errorf("Discard command ID conflict = %v, want %v", conflictErr, rundown.ErrCommandConflict)
	}
	if _, staleErr := commands.DiscardDraftChanges(t.Context(), actor, rundown.DraftHistoryInput{EventID: eventID,
		CommandID: "history-stale-discard", ExpectedDraftRevision: changeC.DraftRevision, ChangeIDs: []int{changeB.Changes[0].ID}}); !errors.Is(staleErr, rundown.ErrDraftRevisionConflict) {
		t.Errorf("stale Discard = %v, want %v", staleErr, rundown.ErrDraftRevisionConflict)
	}
	if _, deniedErr := commands.RevertDraftChange(t.Context(), revoked, rundown.DraftHistoryInput{EventID: eventID,
		CommandID: "history-denied-revert", ExpectedDraftRevision: discarded.DraftRevision, ChangeIDs: []int{changeB.Changes[0].ID}}); !errors.Is(deniedErr, rundown.ErrEventAccessDenied) {
		t.Errorf("denied Revert = %v, want %v", deniedErr, rundown.ErrEventAccessDenied)
	}
	remaining, err := queries.PublishPreview(t.Context(), actor, rundown.PublishPreviewInput{EventID: eventID})
	if err != nil {
		t.Fatalf("preview reactivated history B: %v", err)
	}
	if len(remaining.ChangeIDs) != 1 || remaining.ChangeIDs[0] != changeB.Changes[0].ID {
		t.Fatalf("remaining history = %v, want reactivated B %d", remaining.ChangeIDs, changeB.Changes[0].ID)
	}
	reverted, err := commands.RevertDraftChange(t.Context(), actor, rundown.DraftHistoryInput{EventID: eventID,
		CommandID: "history-revert-b", ExpectedDraftRevision: discarded.DraftRevision, ChangeIDs: []int{changeB.Changes[0].ID}})
	if err != nil {
		t.Fatalf("revert history B to baseline: %v", err)
	}
	if len(reverted.Changes) != 1 || reverted.Changes[0].Status != "Reverted" {
		t.Fatalf("baseline Revert = %+v, want Reverted evidence", reverted)
	}
	history, err := queries.DraftHistory(t.Context(), actor, eventID)
	if err != nil {
		t.Fatalf("read Draft history: %v", err)
	}
	if history.DraftRevision != reverted.DraftRevision || len(history.Changes) == 0 ||
		history.Changes[0].Change.ID != reverted.Changes[0].ID || history.Changes[0].Change.Status != "Reverted" {
		t.Fatalf("Draft history after the baseline Revert = %+v", history)
	}
	if _, deniedErr := queries.DraftHistory(t.Context(), revoked, eventID); !errors.Is(deniedErr, rundown.ErrEventAccessDenied) {
		t.Errorf("Draft history without Event crew authority = %v, want %v", deniedErr, rundown.ErrEventAccessDenied)
	}
	none, err := queries.PublishPreview(t.Context(), actor, rundown.PublishPreviewInput{EventID: eventID})
	if err != nil {
		t.Fatalf("preview baseline Revert: %v", err)
	}
	if len(none.ChangeIDs) != 0 {
		t.Fatalf("baseline Revert changes = %v, want none", none.ChangeIDs)
	}
	if _, err = commands.EditDraft(t.Context(), actor, rundown.EditDraftInput{EventID: eventID,
		CommandID: "history-stale-after-baseline-revert", ExpectedDraftRevision: published.DraftRevision,
		Locations: []rundown.LocationDraftInput{{ID: locationID, Name: "Fresh D", UpdateFields: []string{"name"}}},
	}); err != nil {
		t.Fatalf("stale edit after baseline Revert: %v", err)
	}
}

func TestEditDraftAcceptsEverySessionTypeAndDefaultsLocations(t *testing.T) {
	storage, actor, eventID := openRundownTest(t)
	commands, err := rundown.NewCommands(storage, time.Now, nil, nil)
	if err != nil {
		t.Fatalf("create Rundown Commands: %v", err)
	}
	types := []rundown.SessionType{
		rundown.SessionPresentation, rundown.SessionCompetition, rundown.SessionBreak,
		rundown.SessionActivity, rundown.SessionCeremony, rundown.SessionPerformance, rundown.SessionHold,
	}
	start := time.Date(2026, 8, 21, 8, 0, 0, 0, time.UTC)
	input := rundown.EditDraftInput{
		EventID: eventID, CommandID: "all-session-types", ExpectedDraftRevision: 0,
		Locations: []rundown.LocationDraftInput{{Ref: "main", Name: "Main Hall"}},
		Lanes: []rundown.LaneDraftInput{{
			Ref: "main-lane", Name: "Main Lane", Location: rundown.TargetRef{Ref: "main"},
		}},
	}
	for index, sessionType := range types {
		session := rundown.SessionDraftInput{
			Ref: fmt.Sprintf("session-%d", index), Title: string(sessionType), Type: sessionType,
			AudienceVisibility: rundown.AudienceCrewOnly,
			PlannedStart:       start.Add(time.Duration(index) * time.Hour),
			PlannedEnd:         start.Add(time.Duration(index+1) * time.Hour),
			TimingPolicy:       rundown.TimingFixedDuration, MinimumDuration: 30 * time.Minute,
			StartBoundary: rundown.BoundarySoft, EndBoundary: rundown.BoundarySoft,
			Lanes: []rundown.TargetRef{{Ref: "main-lane"}},
		}
		if sessionType == rundown.SessionCompetition {
			session.SubmissionDeadline = start.Add(-time.Hour)
		}
		input.Sessions = append(input.Sessions, session)
	}
	created, err := commands.EditDraft(t.Context(), actor, input)
	if err != nil {
		t.Fatalf("Edit Draft all Session types: %v", err)
	}
	if len(created.Changes) != 2+len(types) {
		t.Fatalf("Draft Changes = %d, want %d", len(created.Changes), 2+len(types))
	}
}

func TestEditDraftRequiresCompetitionDeadlineDuringTypeChange(t *testing.T) {
	storage, actor, eventID := openRundownTest(t)
	commands, err := rundown.NewCommands(storage, time.Now, nil, nil)
	if err != nil {
		t.Fatalf("create Rundown Commands: %v", err)
	}
	plannedStart := time.Date(2026, 8, 21, 12, 0, 0, 0, time.UTC)
	created, err := commands.EditDraft(t.Context(), actor, rundown.EditDraftInput{
		EventID: eventID, CommandID: "create-presentation-for-competition-change",
		Locations: []rundown.LocationDraftInput{{Ref: "room", Name: "Room"}},
		Lanes: []rundown.LaneDraftInput{{
			Ref: "lane", Name: "Lane", Location: rundown.TargetRef{Ref: "room"},
		}},
		Sessions: []rundown.SessionDraftInput{{
			Ref: "session", Title: "Demo", Type: rundown.SessionPresentation,
			AudienceVisibility: rundown.AudiencePublic,
			PlannedStart:       plannedStart, PlannedEnd: plannedStart.Add(time.Hour),
			TimingPolicy: rundown.TimingFixedEnd, MinimumDuration: 30 * time.Minute,
			StartBoundary: rundown.BoundaryHard, EndBoundary: rundown.BoundaryHard,
			Lanes: []rundown.TargetRef{{Ref: "lane"}},
		}},
	})
	if err != nil {
		t.Fatalf("create Presentation Draft: %v", err)
	}
	var sessionID int
	for _, change := range created.Changes {
		if change.Kind == "CreateSession" {
			sessionID = change.TargetID
		}
	}
	_, err = commands.EditDraft(t.Context(), actor, rundown.EditDraftInput{
		EventID: eventID, CommandID: "reject-deadline-less-competition",
		ExpectedDraftRevision: created.DraftRevision,
		Sessions: []rundown.SessionDraftInput{{
			ID: sessionID, Type: rundown.SessionCompetition, UpdateFields: []string{"type"},
		}},
	})
	var validation *rundown.ValidationError
	if !errors.As(err, &validation) {
		t.Fatalf("deadline-less Competition error = %v, want ValidationError", err)
	}
	changed, err := commands.EditDraft(t.Context(), actor, rundown.EditDraftInput{
		EventID: eventID, CommandID: "configure-competition-deadline",
		ExpectedDraftRevision: created.DraftRevision,
		Sessions: []rundown.SessionDraftInput{{
			ID: sessionID, Type: rundown.SessionCompetition,
			SubmissionDeadline: plannedStart.Add(-30 * time.Minute),
			UpdateFields:       []string{"type", "submission_deadline"},
		}},
	})
	if err != nil || changed.DraftRevision != created.DraftRevision+1 {
		t.Fatalf("configured Competition type change = %+v, %v", changed, err)
	}
}

// publishSessionInput is one memoization-test Publish of an already drafted
// Session change.
type publishSessionInput struct {
	Commands  *rundown.Commands
	Queries   *rundown.Queries
	Actor     auth.Account
	EventID   int
	CommandID string
	ChangeIDs []int
}

// publishDraftedSession publishes exactly one prepared selection.
func publishDraftedSession(t *testing.T, input publishSessionInput) {
	t.Helper()
	preview, err := input.Queries.PublishPreview(t.Context(), input.Actor, rundown.PublishPreviewInput{
		EventID: input.EventID, ChangeIDs: input.ChangeIDs,
	})
	if err != nil {
		t.Fatalf("Publish Preview %s: %v", input.CommandID, err)
	}
	if _, err := input.Commands.Publish(t.Context(), input.Actor, rundown.PublishInput{
		EventID: input.EventID, CommandID: input.CommandID,
		Confirmation: rundown.PublishConfirmation{
			DraftRevision: preview.DraftRevision, PublishedRevision: preview.PublishedRevision,
			ChangeIDs: preview.ChangeIDs, Fingerprint: preview.Fingerprint,
		},
	}); err != nil {
		t.Fatalf("Publish %s: %v", input.CommandID, err)
	}
}

// TestMemoizedCrewRundownFollowsPublishedRevisions covers the risk memoization
// introduces for crew: a Producer who Publishes must see the result on the next
// load even when no live change has moved the stream cursor.
func TestMemoizedCrewRundownFollowsPublishedRevisions(t *testing.T) {
	storage, actor, eventID := openRundownTest(t)
	commands, err := rundown.NewCommands(storage, time.Now, nil, nil)
	if err != nil {
		t.Fatalf("create Rundown Commands: %v", err)
	}
	queries, err := rundown.NewQueries(storage, func() uint64 { return 7 })
	if err != nil {
		t.Fatalf("create Rundown Queries: %v", err)
	}
	plannedStart := time.Date(2026, 8, 21, 8, 0, 0, 0, time.UTC)
	session := func(ref string, title string) rundown.SessionDraftInput {
		return rundown.SessionDraftInput{
			Ref: ref, Title: title, Type: rundown.SessionCeremony,
			AudienceVisibility: rundown.AudiencePublic,
			PlannedStart:       plannedStart, PlannedEnd: plannedStart.Add(time.Hour),
			TimingPolicy: rundown.TimingFixedEnd, MinimumDuration: 30 * time.Minute,
			StartBoundary: rundown.BoundaryHard, EndBoundary: rundown.BoundarySoft,
			Lanes:     []rundown.TargetRef{{Ref: "main-lane"}},
			Locations: []rundown.TargetRef{{Ref: "main"}},
			Tracks:    []rundown.TargetRef{{Ref: "systems"}},
		}
	}
	edited, err := commands.EditDraft(t.Context(), actor, rundown.EditDraftInput{
		EventID: eventID, CommandID: "draft-for-memo", ExpectedDraftRevision: 0,
		Locations: []rundown.LocationDraftInput{{Ref: "main", Name: "Main Hall"}},
		Lanes: []rundown.LaneDraftInput{{
			Ref: "main-lane", Name: "Main Lane", Location: rundown.TargetRef{Ref: "main"},
		}},
		Tracks:   []rundown.TrackDraftInput{{Ref: "systems", Name: "Systems"}},
		Sessions: []rundown.SessionDraftInput{session("opening", "Opening Session"), session("closing", "Closing Session")},
	})
	if err != nil {
		t.Fatalf("Edit Draft: %v", err)
	}
	openingChangeID := edited.Changes[len(edited.Changes)-2].ID
	crew, err := queries.CrewRundown(t.Context(), actor, eventID)
	if err != nil {
		t.Fatalf("Crew Rundown before Publish: %v", err)
	}
	if len(crew.Sessions) != 0 {
		t.Fatalf("Crew Rundown before Publish = %d Sessions, want none", len(crew.Sessions))
	}
	publishDraftedSession(t, publishSessionInput{
		Commands: commands, Queries: queries, Actor: actor, EventID: eventID,
		CommandID: "publish-memo-1", ChangeIDs: []int{openingChangeID},
	})
	crew, err = queries.CrewRundown(t.Context(), actor, eventID)
	if err != nil {
		t.Fatalf("Crew Rundown after first Publish: %v", err)
	}
	if len(crew.Sessions) != 1 || crew.Sessions[0].Title != "Opening Session" {
		t.Fatalf("Crew Rundown after first Publish = %+v, want only the Opening Session", crew.Sessions)
	}
	publishDraftedSession(t, publishSessionInput{
		Commands: commands, Queries: queries, Actor: actor, EventID: eventID,
		CommandID: "publish-memo-2",
	})
	crew, err = queries.CrewRundown(t.Context(), actor, eventID)
	if err != nil {
		t.Fatalf("Crew Rundown after second Publish: %v", err)
	}
	if len(crew.Sessions) != 2 {
		t.Fatalf("Crew Rundown after second Publish = %d Sessions, want both", len(crew.Sessions))
	}
}

func openRundownTest(t *testing.T) (*store.SQLite, auth.Account, int) {
	t.Helper()
	storage, actor, eventID, _ := openRundownTestIn(t)
	return storage, actor, eventID
}

// openRundownTestIn is openRundownTest that also returns the data
// directory, for a test that installs a storage fixture.
func openRundownTestIn(tb testing.TB) (*store.SQLite, auth.Account, int, string) {
	tb.Helper()
	dataDir := tb.TempDir()
	if err := store.Initialize(systemactor.NewContext(tb.Context(), systemactor.HostMaintenance), dataDir); err != nil {
		tb.Fatalf("initialize storage: %v", err)
	}
	storage, err := store.Open(systemactor.NewContext(tb.Context(), systemactor.HostMaintenance), dataDir)
	if err != nil {
		tb.Fatalf("open storage: %v", err)
	}
	tb.Cleanup(func() {
		if closeErr := storage.Close(); closeErr != nil {
			tb.Errorf("close storage: %v", closeErr)
		}
	})
	now := time.Date(2026, 8, 1, 10, 0, 0, 0, time.UTC)
	bootstrapHash := strings.Repeat("b", 64)
	if issueErr := storage.IssueBootstrap(systemactor.NewContext(tb.Context(), systemactor.HostMaintenance), bootstrapHash, now, now.Add(time.Hour)); issueErr != nil {
		tb.Fatalf("issue bootstrap: %v", issueErr)
	}
	created, err := storage.BootstrapAdministrator(systemactor.NewContext(tb.Context(), systemactor.HostMaintenance), store.BootstrapAdministratorParams{
		BootstrapHash: bootstrapHash,
		Name:          "Producer", NormalizedName: "producer", PasswordHash: "test-password-hash",
		SessionHash: strings.Repeat("s", 64), Now: now, SessionExpiry: now.Add(time.Hour),
	})
	if err != nil {
		tb.Fatalf("bootstrap Administrator: %v", err)
	}
	administrator := auth.Account{ID: created.ID, Name: created.Name, Administrator: true}
	eventService, err := events.New(storage, func() time.Time { return now }, nil, nil)
	if err != nil {
		tb.Fatalf("create Event service: %v", err)
	}
	event, err := eventService.Create(tb.Context(), administrator, events.CreateInput{
		Name: "Revision 2026", PlannedStartDate: "2026-08-21", PlannedEndDate: "2026-08-23",
		Timezone: "Europe/Berlin", EventLocale: "de-DE", EventDayBoundary: "06:00",
		CommandID: "create-event-for-rundown",
	})
	if err != nil {
		tb.Fatalf("create Event: %v", err)
	}
	if _, err := eventService.GrantEventAccess(
		tb.Context(), administrator, event.ID, administrator.ID, "Producer", "grant-rundown-producer",
	); err != nil {
		tb.Fatalf("grant Producer: %v", err)
	}
	administrator.EventRoles = map[int]viewer.Role{event.ID: viewer.Producer}
	return storage, administrator, event.ID, dataDir
}

// TestDraftHistoryRefusesAChangeWithoutAPriorValue pins that Discard and
// Revert of a creation return the irreversible sentinel and change nothing.
func TestDraftHistoryRefusesAChangeWithoutAPriorValue(t *testing.T) {
	storage, actor, eventID := openRundownTest(t)
	commands, err := rundown.NewCommands(storage, time.Now, nil, nil)
	if err != nil {
		t.Fatalf("create Rundown Commands: %v", err)
	}
	queries, err := rundown.NewQueries(storage, nil)
	if err != nil {
		t.Fatalf("create Rundown Queries: %v", err)
	}
	created, err := commands.EditDraft(t.Context(), actor, rundown.EditDraftInput{
		EventID: eventID, CommandID: "irreversible-create", ExpectedDraftRevision: 0,
		Locations: []rundown.LocationDraftInput{{Ref: "created", Name: "Created Location"}},
	})
	if err != nil {
		t.Fatalf("create Location: %v", err)
	}
	input := rundown.DraftHistoryInput{
		EventID: eventID, ExpectedDraftRevision: created.DraftRevision,
		ChangeIDs: []int{created.Changes[0].ID},
	}
	input.CommandID = "irreversible-discard"
	if _, discardErr := commands.DiscardDraftChanges(t.Context(), actor, input); !errors.Is(discardErr, rundown.ErrDraftChangeIrreversible) {
		t.Fatalf("Discard of a creation = %v, want %v", discardErr, rundown.ErrDraftChangeIrreversible)
	}
	input.CommandID = "irreversible-revert"
	if _, revertErr := commands.RevertDraftChange(t.Context(), actor, input); !errors.Is(revertErr, rundown.ErrDraftChangeIrreversible) {
		t.Fatalf("Revert of a creation = %v, want %v", revertErr, rundown.ErrDraftChangeIrreversible)
	}
	current, err := queries.PublishPreview(t.Context(), actor, rundown.PublishPreviewInput{EventID: eventID})
	if err != nil {
		t.Fatalf("preview after the refusals: %v", err)
	}
	if current.DraftRevision != created.DraftRevision || len(current.ChangeIDs) != 1 || current.ChangeIDs[0] != created.Changes[0].ID {
		t.Fatalf("Draft after the refusals = revision %d, changes %v", current.DraftRevision, current.ChangeIDs)
	}
}
