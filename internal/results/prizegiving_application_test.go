package results_test

import (
	"bytes"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "github.com/dotwaffle/beamers/ent/runtime"
	"github.com/dotwaffle/beamers/internal/activation"
	"github.com/dotwaffle/beamers/internal/auth"
	"github.com/dotwaffle/beamers/internal/command"
	"github.com/dotwaffle/beamers/internal/events"
	"github.com/dotwaffle/beamers/internal/prizegivingvalue"
	"github.com/dotwaffle/beamers/internal/programcontrol"
	"github.com/dotwaffle/beamers/internal/results"
	"github.com/dotwaffle/beamers/internal/rundown"
	"github.com/dotwaffle/beamers/internal/sessioncontrol"
	"github.com/dotwaffle/beamers/internal/store"
	"github.com/dotwaffle/beamers/internal/systemactor"
	"github.com/dotwaffle/beamers/internal/viewer"
)

func TestPrizegivingPublicCommandsPreflightAndPreview(t *testing.T) {
	t.Parallel()
	storage, actor, eventID, _ := openPrizegivingApplicationTest(t)
	now := func() time.Time {
		return time.Date(2026, 8, 21, 14, 0, 0, 0, time.UTC)
	}
	ceremonyID, competitionID := publishPrizegivingSessions(
		t,
		storage,
		actor,
		eventID,
		now,
	)
	service, err := results.New(storage, now, nil)
	if err != nil {
		t.Fatalf("create Results service: %v", err)
	}
	if _, err = service.DesignatePrizegiving(
		t.Context(),
		actor,
		results.DesignatePrizegivingInput{
			EventID: eventID, CeremonySessionID: ceremonyID,
			CommandID: "designate-prizegiving",
		},
	); err != nil {
		t.Fatalf("designate Prizegiving: %v", err)
	}
	draft, err := service.Save(t.Context(), actor, results.SaveInput{
		EventID: eventID, SessionID: competitionID,
		CommandID: "save-results", Disposition: results.Publish,
		Score: results.ScorePolicy{Type: results.None},
	})
	if err != nil {
		t.Fatalf("save Results: %v", err)
	}
	draft, err = service.MarkReady(t.Context(), actor, results.MarkReadyInput{
		EventID: eventID, SessionID: competitionID,
		CommandID: "mark-results-ready", ExpectedRevision: draft.Revision,
	})
	if err != nil {
		t.Fatalf("mark Results Ready: %v", err)
	}
	item := results.ResultItem{
		Kind: results.ResultItemCompetition, CompetitionSessionID: competitionID,
		DisplayOrder: 1, RevealMethod: "UnknownMethod",
	}
	invalidInput := results.SavePrizegivingPlanInput{
		EventID: eventID, CeremonySessionID: ceremonyID,
		CommandID: "save-invalid-plan", CompetitionSessionIDs: []int{competitionID},
		Sequence: []results.ResultItem{item},
		PublicationOrder: []results.ResultItemRef{
			item.Ref(1),
		},
		Template: results.TextTemplate{
			Revision: 1, Source: "{{call .Command}}",
		},
	}
	invalidPlan, err := service.SavePrizegivingPlan(
		t.Context(),
		actor,
		invalidInput,
	)
	if err != nil {
		t.Fatalf("save editable invalid plan: %v", err)
	}
	revoked := actor
	revoked.EventRoles = nil
	replayed, err := service.SavePrizegivingPlan(
		t.Context(),
		actor,
		invalidInput,
	)
	if err != nil || replayed.Revision != invalidPlan.Revision {
		t.Fatalf("replay Prizegiving plan = %+v, %v", replayed, err)
	}
	conflict := invalidInput
	conflict.Template.Source = "{{.EventTitle}}\n"
	if _, err = service.SavePrizegivingPlan(
		t.Context(),
		actor,
		conflict,
	); !errors.Is(err, results.ErrCommandConflict) {
		t.Fatalf("conflicting Prizegiving command error = %v", err)
	}
	unauthorized := invalidInput
	unauthorized.CommandID = "unauthorized-plan"
	unauthorized.ExpectedRevision = invalidPlan.Revision
	if _, err = service.SavePrizegivingPlan(
		t.Context(),
		revoked,
		unauthorized,
	); !errors.Is(err, results.ErrManageRequired) {
		t.Fatalf("unauthorized Prizegiving command error = %v", err)
	}
	blocked, err := service.RunPrizegivingPreflight(
		t.Context(),
		actor,
		results.RunPrizegivingPreflightInput{
			EventID: eventID, CeremonySessionID: ceremonyID,
			CommandID: "blocked-preflight", ExpectedRevision: invalidPlan.Revision,
		},
	)
	if !errors.Is(err, results.ErrPrizegivingPreflightBlocked) {
		t.Fatalf("blocked Preflight error = %v", err)
	}
	codes := make(map[string]bool, len(blocked.Findings))
	for _, finding := range blocked.Findings {
		codes[finding.Code] = true
	}
	if !codes["invalid_reveal_method"] || !codes["unsafe_results_template"] {
		t.Fatalf("blocked Preflight findings = %+v", blocked.Findings)
	}

	validPlan, err := service.SavePrizegivingPlan(
		t.Context(),
		actor,
		results.SavePrizegivingPlanInput{
			EventID: eventID, CeremonySessionID: ceremonyID,
			CommandID: "save-valid-plan", ExpectedRevision: invalidPlan.Revision,
			CompetitionSessionIDs: []int{competitionID},
			ReleasePolicy:         results.ResultsAllAtCue,
			Template: results.TextTemplate{
				Revision: 2, Source: "{{.EventTitle}}\n",
			},
		},
	)
	if err != nil {
		t.Fatalf("save valid Prizegiving plan: %v", err)
	}
	locked, err := service.RunPrizegivingPreflight(
		t.Context(),
		actor,
		results.RunPrizegivingPreflightInput{
			EventID: eventID, CeremonySessionID: ceremonyID,
			CommandID: "lock-preflight", ExpectedRevision: validPlan.Revision,
		},
	)
	if err != nil ||
		!locked.Plan.Locked ||
		locked.Plan.ReleasePolicy != results.ResultsAllAtCue ||
		locked.Plan.Lock.ReleasePolicy != results.ResultsAllAtCue {
		t.Fatalf("lock Prizegiving = %+v, %v", locked, err)
	}
	beforeCue, err := storage.LoadResultsPublication(
		systemactor.NewContext(t.Context(), systemactor.HostMaintenance),
		eventID,
		store.ResultsPublicationPrizegiving,
		ceremonyID,
	)
	if err != nil || beforeCue.Revision != 0 {
		t.Fatalf("Results Publication before cue = %+v, %v", beforeCue, err)
	}
	released, err := service.FirePrizegivingResultsCue(
		t.Context(),
		actor,
		results.FirePrizegivingResultsCueInput{
			EventID: eventID, CeremonySessionID: ceremonyID,
			CommandID: "release-results-cue",
		},
	)
	if err != nil ||
		released.Revision != 1 ||
		released.Status != results.ResultsPublicationFinal ||
		len(released.Items) != len(locked.Plan.PublicationOrder) {
		t.Fatalf("fire Results release cue = %+v, %v", released, err)
	}
	replayedRelease, err := service.FirePrizegivingResultsCue(
		t.Context(),
		actor,
		results.FirePrizegivingResultsCueInput{
			EventID: eventID, CeremonySessionID: ceremonyID,
			CommandID: "release-results-cue",
		},
	)
	if err != nil || replayedRelease.Revision != released.Revision {
		t.Fatalf("replay Results release cue = %+v, %v", replayedRelease, err)
	}
	if _, err = service.Save(t.Context(), actor, results.SaveInput{
		EventID: eventID, SessionID: competitionID,
		CommandID: "save-later-results", ExpectedRevision: draft.Revision,
		Disposition: results.NoPublicResults, NoPublicReason: "withheld",
		Score: results.ScorePolicy{Type: results.None},
	}); err != nil {
		t.Fatalf("save later Results: %v", err)
	}
	preview, err := service.PreviewPrizegiving(
		t.Context(),
		actor,
		eventID,
		ceremonyID,
		results.PrizegivingPreviewModePreview,
	)
	if err != nil {
		t.Fatalf("Preview Prizegiving: %v", err)
	}
	if preview.Watermark == "" ||
		preview.ResultsText != "Revision 2026\n" ||
		len(preview.CompetitionResults) != 1 ||
		preview.CompetitionResults[0].ID != draft.ID ||
		preview.CompetitionResults[0].Disposition != results.Publish {
		t.Fatalf("Prizegiving Preview = %+v", preview)
	}
}

func TestPrizegivingReleaseBlocksOnTemplateRenderFailure(t *testing.T) {
	t.Parallel()
	storage, actor, eventID, _ := openPrizegivingApplicationTest(t)
	now := func() time.Time {
		return time.Date(2026, 8, 21, 14, 0, 0, 0, time.UTC)
	}
	ceremonyID, competitionID := publishPrizegivingSessions(
		t,
		storage,
		actor,
		eventID,
		now,
	)
	service, err := results.New(storage, now, nil)
	if err != nil {
		t.Fatalf("create Results service: %v", err)
	}
	if _, err = service.DesignatePrizegiving(
		t.Context(),
		actor,
		results.DesignatePrizegivingInput{
			EventID: eventID, CeremonySessionID: ceremonyID,
			CommandID: "designate-render-failure-prizegiving",
		},
	); err != nil {
		t.Fatalf("designate Prizegiving: %v", err)
	}
	draft, err := service.Save(t.Context(), actor, results.SaveInput{
		EventID: eventID, SessionID: competitionID,
		CommandID: "save-render-failure-results", Disposition: results.Publish,
		Score: results.ScorePolicy{Type: results.None},
	})
	if err != nil {
		t.Fatalf("save Results: %v", err)
	}
	if _, err = service.MarkReady(t.Context(), actor, results.MarkReadyInput{
		EventID: eventID, SessionID: competitionID,
		CommandID: "ready-render-failure-results", ExpectedRevision: draft.Revision,
	}); err != nil {
		t.Fatalf("mark Results Ready: %v", err)
	}
	plan, err := service.SavePrizegivingPlan(
		t.Context(),
		actor,
		results.SavePrizegivingPlanInput{
			EventID: eventID, CeremonySessionID: ceremonyID,
			CommandID:             "save-render-failure-plan",
			CompetitionSessionIDs: []int{competitionID},
			ReleasePolicy:         results.ResultsAllAtCue,
			Template: results.TextTemplate{
				Revision: 1, Source: "{{.UndocumentedField}}\n",
			},
		},
	)
	if err != nil {
		t.Fatalf("save render-failure Prizegiving plan: %v", err)
	}
	if _, err = service.RunPrizegivingPreflight(
		t.Context(),
		actor,
		results.RunPrizegivingPreflightInput{
			EventID: eventID, CeremonySessionID: ceremonyID,
			CommandID: "lock-render-failure-plan", ExpectedRevision: plan.Revision,
		},
	); err != nil {
		t.Fatalf("lock render-failure Prizegiving plan: %v", err)
	}
	if _, err = service.PreviewPrizegiving(
		t.Context(),
		actor,
		eventID,
		ceremonyID,
		results.PrizegivingPreviewModePreview,
	); !errors.Is(err, results.ErrResultsRendering) {
		t.Fatalf("render-failure Preview error = %v", err)
	}
	if _, err = service.FirePrizegivingResultsCue(
		t.Context(),
		actor,
		results.FirePrizegivingResultsCueInput{
			EventID: eventID, CeremonySessionID: ceremonyID,
			CommandID: "release-render-failure-results",
		},
	); !errors.Is(err, results.ErrResultsRendering) {
		t.Fatalf("render-failure release error = %v", err)
	}
	stored, err := storage.LoadResultsPublication(
		systemactor.NewContext(t.Context(), systemactor.HostMaintenance),
		eventID,
		store.ResultsPublicationPrizegiving,
		ceremonyID,
	)
	if err != nil || stored.Revision != 0 {
		t.Fatalf("publication after render failure = %+v, %v", stored, err)
	}
}

func TestStandaloneEventAwardsPreflightIsSideEffectFree(t *testing.T) {
	t.Parallel()
	fixture := newStandaloneEventAwardsFixture(t)
	auditsBefore, err := fixture.storage.ListAuditEntries(
		fixture.actor.Context(t.Context()),
	)
	if err != nil {
		t.Fatalf("list Audit Entries before Event Awards Preflight: %v", err)
	}
	blocked, err := fixture.service.PreflightStandaloneEventAwards(
		t.Context(),
		fixture.actor,
		fixture.eventID,
	)
	if err != nil ||
		len(blocked.Findings) != 1 ||
		blocked.Findings[0].Code != "event_awards_not_ready" {
		t.Fatalf("blocked standalone Event Awards Preflight = %+v, %v", blocked, err)
	}
	auditsAfter, err := fixture.storage.ListAuditEntries(
		fixture.actor.Context(t.Context()),
	)
	if err != nil || len(auditsAfter) != len(auditsBefore) {
		t.Fatalf(
			"standalone Event Awards Preflight mutated Audit = %d, want %d, %v",
			len(auditsAfter),
			len(auditsBefore),
			err,
		)
	}
	preflight := fixture.markReady(t)
	if len(preflight.Findings) != 0 ||
		preflight.Lock.EventAwardsDraftRevision != fixture.draft.Revision ||
		preflight.Lock.EventAwardsPathRevision != 1 ||
		len(preflight.Lock.PublicationOrder) != 1 ||
		preflight.Lock.PublicationOrder[0].AwardKey != "community" {
		t.Fatalf("standalone Event Awards Preflight = %+v", preflight)
	}
}

func TestStandaloneEventAwardsReleaseCommandSemantics(t *testing.T) {
	t.Parallel()
	fixture := newStandaloneEventAwardsFixture(t)
	preflight := fixture.markReady(t)
	revoked := fixture.actor
	revoked.EventRoles = nil
	input := results.ReleaseStandaloneEventAwardsInput{
		EventID: fixture.eventID, CommandID: "release-standalone-event-awards",
		ExpectedDraftRevision: preflight.Lock.EventAwardsDraftRevision,
		ExpectedPathRevision:  preflight.Lock.EventAwardsPathRevision,
	}
	unauthorized := input
	unauthorized.CommandID = "reject-unauthorized-standalone-event-awards"
	if _, err := fixture.service.ReleaseStandaloneEventAwards(
		t.Context(),
		revoked,
		unauthorized,
	); !errors.Is(err, results.ErrProducerRequired) {
		t.Fatalf("unauthorized standalone Event Awards release error = %v", err)
	}
	if _, err := fixture.service.ReleaseStandaloneEventAwards(
		t.Context(),
		fixture.actor,
		unauthorized,
	); !errors.Is(err, results.ErrProducerRequired) {
		t.Fatalf("authorized retry of rejected Event Awards release error = %v", err)
	}
	stale := input
	stale.CommandID = "release-stale-standalone-event-awards"
	stale.ExpectedDraftRevision++
	if _, err := fixture.service.ReleaseStandaloneEventAwards(
		t.Context(),
		fixture.actor,
		stale,
	); !errors.Is(err, results.ErrEventAwardsRevision) {
		t.Fatalf("stale standalone Event Awards release error = %v", err)
	}
	released, err := fixture.service.ReleaseStandaloneEventAwards(t.Context(), fixture.actor, input)
	if err != nil ||
		released.Revision != 1 ||
		released.Status != results.ResultsPublicationFinal ||
		len(released.Items) != 1 ||
		released.Items[0].AwardKey != "community" {
		t.Fatalf("release standalone Event Awards = %+v, %v", released, err)
	}
	replayed, err := fixture.service.ReleaseStandaloneEventAwards(t.Context(), revoked, input)
	if err != nil || replayed.Revision != released.Revision {
		t.Fatalf("replay standalone Event Awards release = %+v, %v", replayed, err)
	}
	conflict := input
	conflict.ExpectedPathRevision++
	if _, err = fixture.service.ReleaseStandaloneEventAwards(
		t.Context(),
		fixture.actor,
		conflict,
	); !errors.Is(err, results.ErrCommandConflict) {
		t.Fatalf("conflicting standalone Event Awards release error = %v", err)
	}
	audits, err := fixture.storage.ListAuditEntries(
		fixture.actor.Context(t.Context()),
	)
	if err != nil {
		t.Fatalf("list standalone Event Awards Audit Entries: %v", err)
	}
	releaseAudits := 0
	for _, audit := range audits {
		if audit.Action == "ReleaseStandaloneEventAwards" {
			releaseAudits++
		}
	}
	if releaseAudits != 4 {
		t.Fatalf("standalone Event Awards release Audit count = %d, want 4", releaseAudits)
	}
}

func TestStandaloneEventAwardsPublicFormatsSurviveRestart(t *testing.T) {
	t.Parallel()
	fixture := newStandaloneEventAwardsFixture(t)
	preflight := fixture.markReady(t)
	released, err := fixture.service.ReleaseStandaloneEventAwards(
		t.Context(),
		fixture.actor,
		results.ReleaseStandaloneEventAwardsInput{
			EventID: fixture.eventID, CommandID: "release-durable-event-awards",
			ExpectedDraftRevision: preflight.Lock.EventAwardsDraftRevision,
			ExpectedPathRevision:  preflight.Lock.EventAwardsPathRevision,
		},
	)
	if err != nil {
		t.Fatalf("release durable standalone Event Awards: %v", err)
	}
	artifact, found, err := fixture.service.PublicArtifact(
		t.Context(),
		fixture.eventID,
		results.PublicationScopeEventAwards,
		fixture.eventID,
		released.Revision,
	)
	if err != nil ||
		!found ||
		!strings.Contains(artifact.HTML, "Community Award") ||
		!strings.Contains(artifact.Text, "Community Award") ||
		!strings.Contains(artifact.JSON, `"key": "community"`) ||
		strings.Contains(artifact.JSON, `"key": "jury"`) {
		t.Fatalf("public standalone Event Awards = %+v, %t, %v", artifact, found, err)
	}
	restartedService, err := results.New(fixture.restart(), fixture.now, nil)
	if err != nil {
		t.Fatalf("create restarted Results service: %v", err)
	}
	restartedArtifact, found, err := restartedService.PublicArtifact(
		t.Context(),
		fixture.eventID,
		results.PublicationScopeEventAwards,
		fixture.eventID,
		1,
	)
	if err != nil || !found || restartedArtifact.JSON != artifact.JSON {
		t.Fatalf(
			"restarted public standalone Event Awards = %+v, %t, %v",
			restartedArtifact,
			found,
			err,
		)
	}
	eventArtifact, found, err := restartedService.PublicArtifact(
		t.Context(),
		fixture.eventID,
		results.PublicationScopeEvent,
		fixture.eventID,
		1,
	)
	if err != nil ||
		!found ||
		!strings.Contains(eventArtifact.JSON, `"key": "community"`) ||
		!strings.Contains(eventArtifact.JSON, `"status": "Partial"`) ||
		strings.Contains(eventArtifact.JSON, `"key": "jury"`) {
		t.Fatalf(
			"restarted Event Results = %+v, %t, %v",
			eventArtifact,
			found,
			err,
		)
	}
}

type standaloneEventAwardsFixture struct {
	storage *store.SQLite
	actor   auth.Account
	eventID int
	service *results.Service
	draft   results.EventAwardsDraft
	now     func() time.Time
	restart func() *store.SQLite
}

func newStandaloneEventAwardsFixture(t *testing.T) standaloneEventAwardsFixture {
	t.Helper()
	storage, actor, eventID, control := openPrizegivingApplicationTest(t)
	now := func() time.Time {
		return time.Date(2026, 8, 21, 14, 0, 0, 0, time.UTC)
	}
	ceremonyID, _ := publishPrizegivingSessions(t, storage, actor, eventID, now)
	service, err := results.New(storage, now, nil)
	if err != nil {
		t.Fatalf("create Results service: %v", err)
	}
	if _, err = service.DesignatePrizegiving(
		t.Context(),
		actor,
		results.DesignatePrizegivingInput{
			EventID: eventID, CeremonySessionID: ceremonyID,
			CommandID: "designate-event-awards-prizegiving",
		},
	); err != nil {
		t.Fatalf("designate Event Awards Prizegiving: %v", err)
	}
	draft, err := service.SaveEventAwards(
		t.Context(),
		actor,
		results.SaveEventAwardsInput{
			EventID: eventID, CommandID: "save-event-awards",
			Awards: []results.EventAward{
				{
					Award: results.Award{
						Key: "community", Name: "Community Award",
						Recipients:   []results.AwardRecipient{{DisplayName: "Volunteers"}},
						DisplayOrder: 1,
					},
					ReleasePath: results.AwardReleasePath{Kind: results.StandaloneRelease},
				},
				{
					Award: results.Award{
						Key: "jury", Name: "Jury Award",
						Recipients:   []results.AwardRecipient{{DisplayName: "Finalists"}},
						DisplayOrder: 1,
					},
					ReleasePath: results.AwardReleasePath{
						Kind: results.PrizegivingRelease, PrizegivingSessionID: ceremonyID,
					},
				},
			},
		},
	)
	if err != nil {
		t.Fatalf("save Event Awards: %v", err)
	}
	return standaloneEventAwardsFixture{
		storage: storage, actor: actor, eventID: eventID,
		service: service, draft: draft, now: now, restart: control.restart,
	}
}

func (fixture *standaloneEventAwardsFixture) markReady(
	t *testing.T,
) results.StandaloneEventAwardsPreflight {
	t.Helper()
	draft, err := fixture.service.MarkEventAwardsReady(
		t.Context(),
		fixture.actor,
		results.MarkEventAwardsReadyInput{
			EventID: fixture.eventID, CommandID: "ready-standalone-event-awards",
			ExpectedRevision:     fixture.draft.Revision,
			ReleasePath:          results.AwardReleasePath{Kind: results.StandaloneRelease},
			ExpectedPathRevision: 1,
		},
	)
	if err != nil {
		t.Fatalf("mark standalone Event Awards Ready: %v", err)
	}
	fixture.draft = draft
	preflight, err := fixture.service.PreflightStandaloneEventAwards(
		t.Context(),
		fixture.actor,
		fixture.eventID,
	)
	if err != nil {
		t.Fatalf("preflight standalone Event Awards: %v", err)
	}
	return preflight
}

func TestStandaloneResultsReleaseRequiresReadyUnassignedCompetition(t *testing.T) {
	t.Parallel()
	storage, actor, eventID, _ := openPrizegivingApplicationTest(t)
	now := func() time.Time {
		return time.Date(2026, 8, 21, 14, 0, 0, 0, time.UTC)
	}
	ceremonyID, competitionID := publishPrizegivingSessions(
		t,
		storage,
		actor,
		eventID,
		now,
	)
	service, err := results.New(storage, now, nil)
	if err != nil {
		t.Fatalf("create Results service: %v", err)
	}
	draft, err := service.Save(t.Context(), actor, results.SaveInput{
		EventID: eventID, SessionID: competitionID,
		CommandID: "save-standalone-results", Disposition: results.Publish,
		Score: results.ScorePolicy{Type: results.None},
	})
	if err != nil {
		t.Fatalf("save standalone Results: %v", err)
	}
	scopeInput := results.ReleaseStandaloneResultsInput{
		EventID: eventID, CompetitionSessionID: ceremonyID,
		CommandID: "reject-standalone-results-scope",
	}
	for attempt := range 2 {
		if _, scopeErr := service.ReleaseStandaloneResults(
			t.Context(),
			actor,
			scopeInput,
		); !errors.Is(scopeErr, results.ErrCompetitionPrizegivingAssignment) {
			t.Fatalf("standalone Results scope attempt %d error = %v", attempt+1, scopeErr)
		}
	}
	if _, err = service.ReleaseStandaloneResults(
		t.Context(),
		actor,
		results.ReleaseStandaloneResultsInput{
			EventID: eventID, CompetitionSessionID: competitionID,
			CommandID: "release-unready-standalone-results",
		},
	); !errors.Is(err, results.ErrResultsPublicationRequired) {
		t.Fatalf("unready standalone Results release error = %v", err)
	}
	draft, err = service.MarkReady(t.Context(), actor, results.MarkReadyInput{
		EventID: eventID, SessionID: competitionID,
		CommandID: "ready-standalone-results", ExpectedRevision: draft.Revision,
	})
	if err != nil {
		t.Fatalf("mark standalone Results Ready: %v", err)
	}
	released, err := service.ReleaseStandaloneResults(
		t.Context(),
		actor,
		results.ReleaseStandaloneResultsInput{
			EventID: eventID, CompetitionSessionID: competitionID,
			CommandID: "release-standalone-results",
		},
	)
	if err != nil ||
		released.Revision != 1 ||
		released.Status != results.ResultsPublicationFinal ||
		len(released.Items) != 1 {
		t.Fatalf("release standalone Results = %+v, %v", released, err)
	}
	stored, err := storage.LoadResultsPublication(
		systemactor.NewContext(t.Context(), systemactor.HostMaintenance),
		eventID,
		store.ResultsPublicationStandalone,
		competitionID,
	)
	if err != nil ||
		stored.Lock.ReleasePolicy != results.ResultsStandalone ||
		len(stored.Lock.CompetitionSources) != 1 ||
		stored.Lock.CompetitionSources[0].DraftID != draft.ID ||
		stored.Template.Revision != 1 ||
		!strings.Contains(stored.RenderedHTML, `lang="de-DE" data-locale="de-DE"`) ||
		!strings.Contains(stored.RenderedHTML, "Revision 2026 Results") ||
		!strings.Contains(stored.RenderedText, "Final") ||
		!strings.Contains(stored.RenderedJSON, `"event_locale": "de-DE"`) ||
		!strings.Contains(stored.RenderedJSON, `"content_language": ""`) ||
		!strings.Contains(stored.RenderedJSON, `"schema_version": "1"`) {
		t.Fatalf("stored standalone Results Publication = %+v, %v", stored, err)
	}
	eventPublication, err := storage.LoadResultsPublication(
		systemactor.NewContext(t.Context(), systemactor.HostMaintenance),
		eventID,
		store.ResultsPublicationEvent,
		eventID,
	)
	if err != nil ||
		eventPublication.Revision != 1 ||
		eventPublication.Status != store.ResultsPublicationFinal ||
		len(eventPublication.Items) != 1 {
		t.Fatalf("Event Results Publication = %+v, %v", eventPublication, err)
	}
	publicArtifact, found, err := service.PublicArtifact(
		t.Context(),
		eventID,
		results.PublicationScopeStandalone,
		competitionID,
		stored.Revision,
	)
	if err != nil ||
		!found ||
		publicArtifact.Revision != stored.Revision ||
		publicArtifact.HTML != stored.RenderedHTML ||
		publicArtifact.Text != stored.RenderedText ||
		publicArtifact.JSON != stored.RenderedJSON {
		t.Fatalf("public Results artifact = %+v, %t, %v", publicArtifact, found, err)
	}
	if _, found, err = service.PublicArtifact(
		t.Context(),
		eventID,
		results.PublicationScopeStandalone,
		competitionID,
		stored.Revision+100,
	); err != nil || found {
		t.Fatalf("missing public Results revision found = %t, error = %v", found, err)
	}
	audits, err := storage.ListAuditEntries(actor.Context(t.Context()))
	if err != nil {
		t.Fatalf("list standalone Results Audit Entries: %v", err)
	}
	scopeAudits := 0
	for _, audit := range audits {
		if audit.Action == "ReleaseStandaloneResults" &&
			audit.Reason == "competition_prizegiving_assignment" {
			scopeAudits++
		}
	}
	if scopeAudits != 1 {
		t.Fatalf("standalone Results scope Audit count = %d, want 1", scopeAudits)
	}
	var releasedModel results.PublicResultsPublication
	if err = json.Unmarshal([]byte(stored.RenderedJSON), &releasedModel); err != nil {
		t.Fatalf("decode released Results model: %v", err)
	}
	releasedModel.Items[0].Competition.Title = "Corrected Final"
	defaultTemplate := results.DefaultResultsTextTemplate()
	revoked := actor
	revoked.EventRoles = nil
	saved, err := service.SaveCorrection(t.Context(), actor, results.SaveCorrectionInput{
		EventID: eventID, Scope: results.PublicationScopeStandalone, ScopeSessionID: competitionID,
		CommandID:               "save-standalone-results-correction",
		BasePublicationRevision: stored.Revision,
		PublicationOrder: []results.ResultItemRef{{
			Kind: results.ResultItemCompetition, CompetitionSessionID: competitionID, DisplayOrder: 1,
		}},
		Items:      releasedModel.Items,
		Template:   defaultTemplate,
		CrewReason: "The public title was incomplete.",
		PublicNote: "Competition title corrected.",
	})
	if err != nil || saved.Status != results.CorrectionDraft {
		t.Fatalf("save Results Correction = %+v, %v", saved, err)
	}
	loaded, err := service.GetCorrection(t.Context(), actor, eventID, results.PublicationScopeStandalone, competitionID)
	if err != nil ||
		loaded.Revision != saved.Revision ||
		loaded.Proposal.PublicNote != saved.Proposal.PublicNote {
		t.Fatalf("get Results Correction = %+v, %v", loaded, err)
	}
	reviewInput := results.ReviewCorrectionInput{
		EventID: eventID, Scope: results.PublicationScopeStandalone, ScopeSessionID: competitionID,
		CommandID: "review-standalone-results-correction", ExpectedRevision: saved.Revision,
	}
	staleReview := reviewInput
	staleReview.CommandID, staleReview.ExpectedRevision = "reject-stale-results-correction", saved.Revision+1
	if _, err = service.ReviewCorrection(t.Context(), actor, staleReview); !errors.Is(err, results.ErrCorrectionRevision) {
		t.Fatalf("stale Results Correction review error = %v", err)
	}
	reviewed, err := service.ReviewCorrection(t.Context(), actor, reviewInput)
	if err != nil || reviewed.Status != results.CorrectionReady {
		t.Fatalf("review Results Correction = %+v, %v", reviewed, err)
	}
	if _, err = service.ReviewCorrection(t.Context(), revoked, staleReview); !errors.Is(err, results.ErrCorrectionRevision) {
		t.Fatalf("retried stale Results Correction review error = %v", err)
	}
	publishInput := results.ReviewCorrectionInput{
		EventID: eventID, Scope: results.PublicationScopeStandalone, ScopeSessionID: competitionID,
		CommandID: "publish-standalone-results-correction", ExpectedRevision: reviewed.Revision,
	}
	corrected, err := service.PublishCorrection(t.Context(), actor, publishInput)
	if err != nil ||
		corrected.Correction.Status != results.CorrectionPublished ||
		corrected.Publication.Revision != stored.Revision+1 {
		t.Fatalf("publish Results Correction = %+v, %v", corrected, err)
	}
	replayedCorrection, err := service.PublishCorrection(t.Context(), revoked, publishInput)
	if err != nil || replayedCorrection.Publication.Revision != corrected.Publication.Revision {
		t.Fatalf("replay Results Correction = %+v, %v", replayedCorrection, err)
	}
	latest, err := storage.LoadResultsPublication(
		systemactor.NewContext(t.Context(), systemactor.HostMaintenance),
		eventID,
		store.ResultsPublicationStandalone,
		competitionID,
	)
	if err != nil ||
		latest.ResultsCorrectionRevision != corrected.Correction.Revision ||
		!strings.Contains(latest.RenderedHTML, "Corrected Final") ||
		!strings.Contains(latest.RenderedText, "Competition title corrected.") ||
		!strings.Contains(latest.RenderedJSON, `"previous_revision": 1`) {
		t.Fatalf("corrected Results Publication = %+v, %v", latest, err)
	}
	eventPublication, err = storage.LoadResultsPublication(
		systemactor.NewContext(t.Context(), systemactor.HostMaintenance),
		eventID,
		store.ResultsPublicationEvent,
		eventID,
	)
	if err != nil ||
		eventPublication.Revision != 2 ||
		eventPublication.Status != store.ResultsPublicationFinal ||
		!strings.Contains(eventPublication.RenderedHTML, "Corrected Final") ||
		!strings.Contains(eventPublication.RenderedText, "Competition title corrected.") ||
		!strings.Contains(eventPublication.RenderedJSON, `"previous_revision": 1`) {
		t.Fatalf("corrected Event Results Publication = %+v, %v", eventPublication, err)
	}
	original, found, err := storage.Results().LoadResultsPublicationRevision(
		systemactor.NewContext(t.Context(), systemactor.HostMaintenance),
		eventID,
		store.ResultsPublicationStandalone,
		competitionID,
		1,
	)
	if err != nil ||
		!found ||
		strings.Contains(original.RenderedJSON, "Competition title corrected.") {
		t.Fatalf("original Results Publication = %+v, %t, %v", original, found, err)
	}
	history, err := service.GetCorrectionHistory(t.Context(), actor, eventID, results.PublicationScopeStandalone, competitionID)
	if err != nil ||
		len(history.Corrections) != 3 ||
		len(history.Publications) != 2 ||
		strings.Contains(history.Publications[0].JSON, "Competition title corrected.") ||
		!strings.Contains(history.Publications[1].JSON, "Competition title corrected.") {
		t.Fatalf("Results Correction history = %+v, %v", history, err)
	}
	audits, err = storage.ListAuditEntries(actor.Context(t.Context()))
	if err != nil {
		t.Fatalf("list Results Correction Audit Entries: %v", err)
	}
	correctionAudits := 0
	for _, audit := range audits {
		if strings.Contains(audit.Action, "Attachment") {
			t.Fatalf("Results Correction retriggered Attachment action: %+v", audit)
		}
		if strings.Contains(audit.Action, "ResultsCorrection") {
			correctionAudits++
			if audit.Reason == "correction_revision" {
				continue
			}
			if audit.Reason != "The public title was incomplete." ||
				audit.Note != "Competition title corrected." {
				t.Fatalf("Results Correction Audit evidence = %+v", audit)
			}
		}
	}
	if correctionAudits != 4 {
		t.Fatalf("Results Correction Audit count = %d, want 4", correctionAudits)
	}
	if _, err = service.DesignatePrizegiving(
		t.Context(),
		actor,
		results.DesignatePrizegivingInput{
			EventID: eventID, CeremonySessionID: ceremonyID,
			CommandID: "designate-after-standalone-release",
		},
	); err != nil {
		t.Fatalf("designate Prizegiving after standalone release: %v", err)
	}
	if _, err = service.SavePrizegivingPlan(
		t.Context(),
		actor,
		results.SavePrizegivingPlanInput{
			EventID: eventID, CeremonySessionID: ceremonyID,
			CommandID:             "assign-published-standalone-results",
			CompetitionSessionIDs: []int{competitionID},
			Sequence: []results.ResultItem{{
				Kind: results.ResultItemCompetition, CompetitionSessionID: competitionID,
				DisplayOrder: 1, RevealMethod: results.RevealStatic,
			}},
			PublicationOrder: []results.ResultItemRef{{
				Kind: results.ResultItemCompetition, CompetitionSessionID: competitionID,
				DisplayOrder: 1,
			}},
			ReleasePolicy: results.ResultsProgressiveOnReveal,
			Template:      results.TextTemplate{Revision: 1, Source: "{{.EventTitle}}\n"},
		},
	); !errors.Is(err, results.ErrCompetitionPrizegivingAssignment) {
		t.Fatalf("assign published standalone Results error = %v", err)
	}

	var legacyModel results.PublicResultsPublication
	if err = json.Unmarshal([]byte(original.RenderedJSON), &legacyModel); err != nil {
		t.Fatalf("decode legacy Results model: %v", err)
	}
	legacyModel.Event.ID = 0
	legacyModel.Event.Slug = ""
	legacyJSON, err := json.Marshal(legacyModel)
	if err != nil {
		t.Fatalf("encode legacy Results model: %v", err)
	}
	var legacySource store.ResultsPublicationRenderSource
	if err = json.Unmarshal(stored.Lock.RenderSource, &legacySource); err != nil {
		t.Fatalf("decode legacy Results render source: %v", err)
	}
	legacySource.EventID = 0
	legacySource.EventSlug = ""
	legacyLock := stored.Lock
	legacyLock.RenderSource, err = json.Marshal(legacySource)
	if err != nil {
		t.Fatalf("encode legacy Results render source: %v", err)
	}
	transaction, err := storage.BeginCommand(actor.Context(t.Context()))
	if err != nil {
		t.Fatalf("begin legacy Results Publication: %v", err)
	}
	legacyPublication, err := transaction.Results().AppendResultsPublication(
		actor.Context(t.Context()),
		store.AppendResultsPublicationParams{
			EventID: eventID, Scope: store.ResultsPublicationPrizegiving,
			ScopeSessionID: ceremonyID, Policy: stored.Policy, Status: stored.Status,
			Items: stored.Items, Lock: legacyLock, Template: stored.Template,
			RenderedHTML: stored.RenderedHTML, RenderedText: stored.RenderedText,
			RenderedJSON: string(legacyJSON), CreatedByAccountID: actor.ID, Now: now(),
		},
	)
	if err != nil {
		t.Fatalf("append legacy Results Publication: %v", err)
	}
	if err = transaction.Commit(); err != nil {
		t.Fatalf("commit legacy Results Publication: %v", err)
	}
	legacyModel.Items[0].Competition.Title = "Legacy Corrected Final"
	legacyCorrection, err := service.SaveCorrection(
		t.Context(),
		actor,
		results.SaveCorrectionInput{
			EventID: eventID, Scope: results.PublicationScopePrizegiving,
			ScopeSessionID: ceremonyID, CommandID: "save-legacy-results-correction",
			BasePublicationRevision: legacyPublication.Revision,
			PublicationOrder: []results.ResultItemRef{{
				Kind: results.ResultItemCompetition, CompetitionSessionID: competitionID,
				DisplayOrder: 1,
			}},
			Items: legacyModel.Items, Template: defaultTemplate,
			CrewReason: "Exercise a pre-identity Results publication.",
		},
	)
	if err != nil {
		t.Fatalf("save legacy Results Correction: %v", err)
	}
	legacyCorrection, err = service.ReviewCorrection(
		t.Context(),
		actor,
		results.ReviewCorrectionInput{
			EventID: eventID, Scope: results.PublicationScopePrizegiving,
			ScopeSessionID: ceremonyID, CommandID: "review-legacy-results-correction",
			ExpectedRevision: legacyCorrection.Revision,
		},
	)
	if err != nil || legacyCorrection.Status != results.CorrectionReady {
		t.Fatalf("review legacy Results Correction = %+v, %v", legacyCorrection, err)
	}
}

func TestStandaloneNoPublicResultsReleaseDoesNotRequireReadyReview(t *testing.T) {
	t.Parallel()
	storage, actor, eventID, _ := openPrizegivingApplicationTest(t)
	now := func() time.Time {
		return time.Date(2026, 8, 21, 14, 0, 0, 0, time.UTC)
	}
	_, competitionID := publishPrizegivingSessions(
		t,
		storage,
		actor,
		eventID,
		now,
	)
	service, err := results.New(storage, now, nil)
	if err != nil {
		t.Fatalf("create Results service: %v", err)
	}
	if _, err = service.Save(t.Context(), actor, results.SaveInput{
		EventID: eventID, SessionID: competitionID,
		CommandID:      "save-standalone-no-public-results",
		Disposition:    results.NoPublicResults,
		NoPublicReason: "organizer decision",
		Score:          results.ScorePolicy{Type: results.None},
	}); err != nil {
		t.Fatalf("save standalone No Public Results: %v", err)
	}
	released, err := service.ReleaseStandaloneResults(
		t.Context(),
		actor,
		results.ReleaseStandaloneResultsInput{
			EventID: eventID, CompetitionSessionID: competitionID,
			CommandID: "release-standalone-no-public-results",
		},
	)
	if err != nil ||
		released.Status != results.ResultsPublicationFinal ||
		len(released.Items) != 1 ||
		released.Items[0].Kind != results.ResultItemNoPublicResults {
		t.Fatalf("release standalone No Public Results = %+v, %v", released, err)
	}
	eventPublication, err := storage.LoadResultsPublication(
		systemactor.NewContext(t.Context(), systemactor.HostMaintenance),
		eventID,
		store.ResultsPublicationEvent,
		eventID,
	)
	if err != nil ||
		eventPublication.Status != store.ResultsPublicationFinal ||
		len(eventPublication.Items) != 1 ||
		eventPublication.Items[0].Kind != prizegivingvalue.ItemNoPublicResults {
		t.Fatalf("No Public Results Event Publication = %+v, %v", eventPublication, err)
	}
}

func TestPrizegivingPublicProgramControlRevealsLockedResult(t *testing.T) {
	t.Parallel()
	storage, actor, eventID, control := openPrizegivingApplicationTest(t)
	nowValue := time.Date(2026, 8, 21, 14, 0, 0, 0, time.UTC)
	now := func() time.Time { return nowValue }
	ceremonyID, competitionID := publishPrizegivingSessions(
		t,
		storage,
		actor,
		eventID,
		now,
	)
	resultsService, err := results.New(storage, now, nil)
	if err != nil {
		t.Fatalf("create Results service: %v", err)
	}
	if _, err = resultsService.DesignatePrizegiving(
		t.Context(),
		actor,
		results.DesignatePrizegivingInput{
			EventID: eventID, CeremonySessionID: ceremonyID,
			CommandID: "designate-public-program-prizegiving",
		},
	); err != nil {
		t.Fatalf("designate Prizegiving: %v", err)
	}
	draft, err := resultsService.Save(t.Context(), actor, results.SaveInput{
		EventID: eventID, SessionID: competitionID,
		CommandID: "save-public-program-results", Disposition: results.Publish,
		Score: results.ScorePolicy{Type: results.None},
	})
	if err != nil {
		t.Fatalf("save Results: %v", err)
	}
	draft, err = resultsService.SaveCompetitionAwards(
		t.Context(),
		actor,
		results.SaveCompetitionAwardsInput{
			EventID: eventID, SessionID: competitionID,
			CommandID:        "save-public-program-award",
			ExpectedRevision: draft.Revision,
			Awards: []results.Award{{
				Key: "jury", Name: "Jury Award", Promoted: true,
				DisplayOrder: 1,
				Recipients: []results.AwardRecipient{{
					DisplayName: "Team One",
				}},
			}},
		},
	)
	if err != nil {
		t.Fatalf("save promoted Competition Award: %v", err)
	}
	if _, err = resultsService.MarkReady(
		t.Context(),
		actor,
		results.MarkReadyInput{
			EventID: eventID, SessionID: competitionID,
			CommandID:        "ready-public-program-results",
			ExpectedRevision: draft.Revision,
		},
	); err != nil {
		t.Fatalf("mark Results Ready: %v", err)
	}
	item := results.ResultItem{
		Kind: results.ResultItemCompetition, CompetitionSessionID: competitionID,
		DisplayOrder: 1, RevealMethod: results.RevealSequentialPodium,
	}
	awardItem := results.ResultItem{
		Kind:                 results.ResultItemCompetitionAward,
		CompetitionSessionID: competitionID,
		AwardKey:             "jury",
		DisplayOrder:         2,
		RevealMethod:         results.RevealStatic,
	}
	plan, err := resultsService.SavePrizegivingPlan(
		t.Context(),
		actor,
		results.SavePrizegivingPlanInput{
			EventID: eventID, CeremonySessionID: ceremonyID,
			CommandID:             "save-public-program-plan",
			CompetitionSessionIDs: []int{competitionID},
			Sequence:              []results.ResultItem{item, awardItem},
			PublicationOrder: []results.ResultItemRef{
				item.Ref(1),
				awardItem.Ref(2),
			},
			Template: results.TextTemplate{
				Revision: 1, Source: "{{.EventTitle}}\n",
			},
		},
	)
	if err != nil {
		t.Fatalf("save Prizegiving plan: %v", err)
	}
	if _, err = resultsService.RunPrizegivingPreflight(
		t.Context(),
		actor,
		results.RunPrizegivingPreflightInput{
			EventID: eventID, CeremonySessionID: ceremonyID,
			CommandID:        "lock-public-program-plan",
			ExpectedRevision: plan.Revision,
		},
	); err != nil {
		t.Fatalf("lock Prizegiving plan: %v", err)
	}
	activationService, err := activation.New(storage, now, nil, nil)
	if err != nil {
		t.Fatalf("create Activation service: %v", err)
	}
	preflight, err := activationService.Preflight(t.Context(), actor, eventID)
	if err != nil {
		t.Fatalf("preflight Event activation: %v", err)
	}
	if _, err = activationService.Activate(
		t.Context(),
		actor,
		activation.ActivateInput{
			EventID: eventID, CommandID: "activate-public-program-event",
			Confirmation: preflight.Confirmation,
		},
	); err != nil {
		t.Fatalf("activate Event: %v", err)
	}
	var sessionDisplayNotifications, scheduleNotifications int
	sessionService, err := sessioncontrol.New(
		storage,
		resultsService,
		now,
		func() { sessionDisplayNotifications++ },
		func() { scheduleNotifications++ },
	)
	if err != nil {
		t.Fatalf("create Session control: %v", err)
	}
	startInput := sessioncontrol.StartInput{
		EventID: eventID, SessionID: ceremonyID,
		CommandID: "start-public-program-prizegiving",
	}
	started, err := sessionService.Start(t.Context(), actor, startInput)
	if err != nil {
		t.Fatalf("start Prizegiving: %v", err)
	}
	if sessionDisplayNotifications != 1 || scheduleNotifications != 1 {
		t.Fatalf(
			"Session notifications = display %d, schedule %d",
			sessionDisplayNotifications, scheduleNotifications,
		)
	}
	if _, err = sessionService.Start(t.Context(), actor, startInput); err != nil {
		t.Fatalf("replay Prizegiving start: %v", err)
	}
	if sessionDisplayNotifications != 2 || scheduleNotifications != 2 {
		t.Fatalf(
			"replayed Session notifications = display %d, schedule %d",
			sessionDisplayNotifications, scheduleNotifications,
		)
	}
	conflictingStart := startInput
	conflictingStart.ExpectedLiveStateRevision = 1
	if _, err = sessionService.Start(
		t.Context(), actor, conflictingStart,
	); !errors.Is(err, sessioncontrol.ErrCommandConflict) {
		t.Fatalf("conflicting Prizegiving start error = %v", err)
	}
	if sessionDisplayNotifications != 2 || scheduleNotifications != 2 {
		t.Fatalf(
			"conflicting Session notifications = display %d, schedule %d",
			sessionDisplayNotifications, scheduleNotifications,
		)
	}
	var displayNotifications, programNotifications, votingNotifications int
	programService, err := programcontrol.New(
		storage,
		resultsService,
		now,
		func() { displayNotifications++ },
		func() { programNotifications++ },
		func() { votingNotifications++ },
	)
	if err != nil {
		t.Fatalf("create Program control: %v", err)
	}
	claimed, err := programService.Control(
		t.Context(),
		actor,
		programcontrol.ControlInput{
			EventID: eventID, SessionID: ceremonyID,
			Action: programcontrol.ControlClaim, CommandID: "claim-public-program",
		},
	)
	if err != nil {
		t.Fatalf("claim Program Channel: %v", err)
	}
	if displayNotifications != 0 || programNotifications != 1 || votingNotifications != 0 {
		t.Fatalf(
			"Program claim notifications = display %d, program %d, voting %d",
			displayNotifications, programNotifications, votingNotifications,
		)
	}
	taken, err := programService.Take(t.Context(), actor, programcontrol.TakeInput{
		EventID: eventID, SessionID: ceremonyID,
		CommandID:               "take-public-program-result",
		ExpectedRevision:        claimed.Channel.Revision,
		ExpectedControlRevision: claimed.ControlRevision,
		Item:                    claimed.Preview,
	})
	if err != nil {
		t.Fatalf("Take Result: %v", err)
	}
	if !taken.Committed ||
		taken.State.Channel.Output.Result == nil ||
		taken.State.Channel.Output.Result.Status != "Taken" ||
		taken.State.Channel.Output.Result.Release != "Held" ||
		taken.State.Preview.Result == nil ||
		taken.State.Preview.Result.Ref.AwardKey != "jury" {
		t.Fatalf("Taken Program Result = %+v", taken)
	}
	if displayNotifications != 1 || programNotifications != 2 || votingNotifications != 0 {
		t.Fatalf(
			"Program Result Take notifications = display %d, program %d, voting %d",
			displayNotifications, programNotifications, votingNotifications,
		)
	}
	if _, err = programService.Take(
		t.Context(),
		actor,
		programcontrol.TakeInput{
			EventID: eventID, SessionID: ceremonyID,
			CommandID:               "premature-second-result",
			ExpectedRevision:        taken.State.Channel.Revision,
			ExpectedControlRevision: taken.State.ControlRevision,
			Item:                    taken.State.Preview,
		},
	); !errors.Is(err, programcontrol.ErrResultRevealRunning) {
		t.Fatalf("premature second Result Take error = %v", err)
	}
	revealInput := programcontrol.ResultActionInput{
		EventID: eventID, SessionID: ceremonyID,
		CommandID:               "reveal-public-program-result",
		Action:                  programcontrol.ResultReveal,
		Item:                    taken.State.Channel.Output,
		ExpectedProgramRevision: taken.State.Channel.Revision,
		ExpectedControlRevision: taken.State.ControlRevision,
	}
	revealing, err := programService.ActOnResult(t.Context(), actor, revealInput)
	if err != nil {
		t.Fatalf("Reveal Result: %v", err)
	}
	if revealingResult := revealing.State.Channel.Output.Result; revealingResult == nil ||
		revealingResult.Status != "Revealing" || revealingResult.Release != "Held" {
		t.Fatalf("Revealing Program Result = %+v", revealing)
	}
	if displayNotifications != 2 || programNotifications != 3 || votingNotifications != 0 {
		t.Fatalf(
			"Result action notifications = display %d, program %d, voting %d",
			displayNotifications, programNotifications, votingNotifications,
		)
	}
	if _, err = programService.ActOnResult(t.Context(), actor, revealInput); err != nil {
		t.Fatalf("replay Reveal Result: %v", err)
	}
	if displayNotifications != 3 || programNotifications != 4 || votingNotifications != 0 {
		t.Fatalf(
			"replayed Result notifications = display %d, program %d, voting %d",
			displayNotifications, programNotifications, votingNotifications,
		)
	}
	secondReveal := revealInput
	secondReveal.CommandID = "reject-second-reveal"
	secondReveal.Item = revealing.State.Channel.Output
	secondReveal.ExpectedProgramRevision = revealing.State.Channel.Revision
	secondReveal.ExpectedControlRevision = revealing.State.ControlRevision
	if _, retryErr := programService.ActOnResult(
		t.Context(), actor, secondReveal,
	); !errors.Is(retryErr, programcontrol.ErrResultTransition) {
		t.Fatalf("second Reveal error = %v, want %v", retryErr, programcontrol.ErrResultTransition)
	}
	if displayNotifications != 3 || programNotifications != 4 || votingNotifications != 0 {
		t.Fatalf(
			"rejected Reveal notifications = display %d, program %d, voting %d",
			displayNotifications, programNotifications, votingNotifications,
		)
	}
	beforeElapsed, err := storage.LoadResultsPublication(
		systemactor.NewContext(t.Context(), systemactor.HostMaintenance),
		eventID,
		store.ResultsPublicationPrizegiving,
		ceremonyID,
	)
	if err != nil || beforeElapsed.Revision != 0 {
		t.Fatalf("Publication before elapsed Reveal = %+v, %v", beforeElapsed, err)
	}
	nowValue = nowValue.Add(3 * time.Second)
	// The control View of the channel read commits nothing. The host pass
	// of the reconciler publishes the elapsed Reveal.
	revealedView, err := programService.ControlView(
		t.Context(),
		actor,
		eventID,
		ceremonyID,
	)
	if err != nil {
		t.Fatalf("restore elapsed Result Reveal: %v", err)
	}
	revealed := revealedView.State
	if revealed.Channel.Output.Result.Status != "Revealed" ||
		revealed.Channel.Output.Result.Release != "Ready" ||
		revealed.Channel.Output.Result.CompetitionResults.ID != draft.ID {
		t.Fatalf("restored Program Result = %+v", revealed)
	}
	afterRead, err := storage.LoadResultsPublication(
		systemactor.NewContext(t.Context(), systemactor.HostMaintenance),
		eventID,
		store.ResultsPublicationPrizegiving,
		ceremonyID,
	)
	if err != nil || afterRead.Revision != 0 {
		t.Fatalf("Publication after the channel read = %+v, %v", afterRead, err)
	}
	if outcome, passErr := resultsService.CompleteTimedReveals(t.Context(), results.CompleteTimedRevealsInput{
		EventID: eventID, SessionID: ceremonyID, Caller: results.CallerReconciler,
	}); passErr != nil || outcome != results.TimedRevealPublished {
		t.Fatalf("host pass = %q, %v", outcome, passErr)
	}
	progressive, err := storage.LoadResultsPublication(
		systemactor.NewContext(t.Context(), systemactor.HostMaintenance),
		eventID,
		store.ResultsPublicationPrizegiving,
		ceremonyID,
	)
	if err != nil ||
		progressive.Revision != 1 ||
		progressive.Status != store.ResultsPublicationPartial ||
		len(progressive.Items) != 1 ||
		progressive.Items[0].Kind != "CompetitionResults" {
		t.Fatalf("Progressive Publication after Reveal = %+v, %v", progressive, err)
	}
	audits, err := storage.ListAuditEntries(actor.Context(t.Context()))
	if err != nil {
		t.Fatalf("list Progressive Publication Audit Entries: %v", err)
	}
	reconciliations := 0
	for _, audit := range audits {
		if audit.Action == "CompleteTimedResultReveal" && audit.ActorKind == "Host" {
			reconciliations++
		}
	}
	if reconciliations != 1 {
		t.Fatalf("Progressive Publication Audit Entries = %d, want 1", reconciliations)
	}
	if receipts := control.hostReceipts(); receipts != 1 {
		t.Fatalf("host receipts after the pass = %d, want 1", receipts)
	}
	if _, err = programService.ControlView(
		t.Context(),
		actor,
		eventID,
		ceremonyID,
	); err != nil {
		t.Fatalf("repeat current Program state: %v", err)
	}
	if outcome, passErr := resultsService.CompleteTimedReveals(t.Context(), results.CompleteTimedRevealsInput{
		EventID: eventID, SessionID: ceremonyID, Caller: results.CallerReconciler,
	}); passErr != nil || outcome != results.TimedRevealNothing {
		t.Fatalf("second host pass = %q, %v", outcome, passErr)
	}
	audits, err = storage.ListAuditEntries(actor.Context(t.Context()))
	if err != nil {
		t.Fatalf("relist Progressive Publication Audit Entries: %v", err)
	}
	reconciliations = 0
	for _, audit := range audits {
		if audit.Action == "CompleteTimedResultReveal" && audit.ActorKind == "Host" {
			reconciliations++
		}
	}
	if reconciliations != 1 {
		t.Fatalf("replayed Progressive Publication Audit Entries = %d, want 1", reconciliations)
	}
	if receipts := control.hostReceipts(); receipts != 1 {
		t.Fatalf("host receipts after the second pass = %d, want 1", receipts)
	}
	replayed, err := programService.ActOnResult(
		t.Context(),
		actor,
		programcontrol.ResultActionInput{
			EventID: eventID, SessionID: ceremonyID,
			CommandID:               "replay-public-program-result",
			Action:                  programcontrol.ResultReplayReveal,
			Item:                    revealed.Channel.Output,
			ExpectedProgramRevision: revealed.Channel.Revision,
			ExpectedControlRevision: revealed.ControlRevision,
		},
	)
	if err != nil {
		t.Fatalf("Replay Result: %v", err)
	}
	// Replay starts a new presentation only: the status and the release stay,
	// and the Program revision moves so that Displays restart it.
	if !replayed.Committed ||
		!replayed.State.Channel.Output.Result.Replay ||
		replayed.State.Channel.Output.Result.RevealSeed !=
			revealed.Channel.Output.Result.RevealSeed ||
		replayed.State.Channel.Output.Result.Status != "Revealed" ||
		replayed.State.Channel.Output.Result.Release !=
			revealed.Channel.Output.Result.Release ||
		replayed.State.Channel.Revision <= revealed.Channel.Revision {
		t.Fatalf("Replayed Program Result = %+v", replayed)
	}
	afterReplay, err := storage.LoadResultsPublication(
		systemactor.NewContext(t.Context(), systemactor.HostMaintenance),
		eventID,
		store.ResultsPublicationPrizegiving,
		ceremonyID,
	)
	if err != nil || afterReplay.Revision != progressive.Revision {
		t.Fatalf("Progressive Publication after Replay = %+v, %v", afterReplay, err)
	}
	secondTaken, err := programService.Take(
		t.Context(),
		actor,
		programcontrol.TakeInput{
			EventID: eventID, SessionID: ceremonyID,
			CommandID:               "take-second-public-program-result",
			ExpectedRevision:        replayed.State.Channel.Revision,
			ExpectedControlRevision: replayed.State.ControlRevision,
			Item:                    replayed.State.Preview,
		},
	)
	if err != nil ||
		secondTaken.State.Channel.Output.Result == nil ||
		secondTaken.State.Channel.Output.Result.Ref.AwardKey != "jury" {
		t.Fatalf("Take second Result after resolution = %+v, %v", secondTaken, err)
	}
	// A Result action while the Event is not Active is a recorded refusal
	// of the store check, also on its repeat.
	control.setActiveEvent(nil)
	for attempt := range 2 {
		_, err = programService.ActOnResult(
			t.Context(),
			actor,
			programcontrol.ResultActionInput{
				EventID: eventID, SessionID: ceremonyID,
				CommandID:               "reveal-without-active-event",
				Action:                  programcontrol.ResultReveal,
				Item:                    secondTaken.State.Channel.Output,
				ExpectedProgramRevision: secondTaken.State.Channel.Revision,
				ExpectedControlRevision: secondTaken.State.ControlRevision,
			},
		)
		if !errors.Is(err, programcontrol.ErrEventNotActive) || !command.Recorded(err) {
			t.Fatalf("Reveal without an Active Event, attempt %d = %v, want a recorded refusal", attempt, err)
		}
	}
	control.setActiveEvent(eventID)
	secondRevealed, err := programService.ActOnResult(
		t.Context(),
		actor,
		programcontrol.ResultActionInput{
			EventID: eventID, SessionID: ceremonyID,
			CommandID:               "reveal-second-public-program-result",
			Action:                  programcontrol.ResultReveal,
			Item:                    secondTaken.State.Channel.Output,
			ExpectedProgramRevision: secondTaken.State.Channel.Revision,
			ExpectedControlRevision: secondTaken.State.ControlRevision,
		},
	)
	if err != nil ||
		secondRevealed.State.Channel.Output.Result.Status != "Revealed" {
		t.Fatalf("Reveal second static Result = %+v, %v", secondRevealed, err)
	}
	progressive, err = storage.LoadResultsPublication(
		systemactor.NewContext(t.Context(), systemactor.HostMaintenance),
		eventID,
		store.ResultsPublicationPrizegiving,
		ceremonyID,
	)
	if err != nil ||
		progressive.Revision != 2 ||
		progressive.Status != store.ResultsPublicationPartial ||
		len(progressive.Items) != 2 {
		t.Fatalf("Progressive Publication after static Reveal = %+v, %v", progressive, err)
	}
	rolledBack, err := storage.BeginCommand(actor.Context(t.Context()))
	if err != nil {
		t.Fatalf("begin rolled-back Ceremony End: %v", err)
	}
	candidate, changed, err := resultsService.CompletePrizegivingPublication(
		actor.Context(t.Context()),
		actor,
		rolledBack,
		results.CompletePrizegivingPublicationInput{
			EventID: eventID, CeremonySessionID: ceremonyID, Now: now(),
		},
	)
	if err != nil ||
		!changed ||
		candidate.Revision != 3 ||
		candidate.Status != results.ResultsPublicationFinal {
		t.Fatalf("rolled-back Ceremony End candidate = %+v, %t, %v", candidate, changed, err)
	}
	if err = rolledBack.Rollback(); err != nil {
		t.Fatalf("roll back Ceremony End: %v", err)
	}
	afterRollback, err := storage.LoadResultsPublication(
		systemactor.NewContext(t.Context(), systemactor.HostMaintenance),
		eventID,
		store.ResultsPublicationPrizegiving,
		ceremonyID,
	)
	if err != nil || afterRollback.Revision != progressive.Revision {
		t.Fatalf("Publication after rollback = %+v, %v", afterRollback, err)
	}
	eventAfterRollback, err := storage.LoadResultsPublication(
		systemactor.NewContext(t.Context(), systemactor.HostMaintenance),
		eventID,
		store.ResultsPublicationEvent,
		eventID,
	)
	if err != nil || eventAfterRollback.Revision != progressive.Revision {
		t.Fatalf("Event Publication after rollback = %+v, %v", eventAfterRollback, err)
	}
	ended, err := sessionService.End(
		t.Context(),
		actor,
		sessioncontrol.EndInput{
			EventID: eventID, SessionID: ceremonyID,
			CommandID:                 "end-public-program-prizegiving",
			ExpectedLiveStateRevision: started.LiveStateRevision,
		},
	)
	if err != nil || ended.Lifecycle != "Ended" {
		t.Fatalf("end resolved Prizegiving = %+v, %v", ended, err)
	}
	// A Replay sent before the End and delivered after it must not restart
	// the presentation: the refusal is recorded, also for its repeat.
	delayedReplay := programcontrol.ResultActionInput{
		EventID: eventID, SessionID: ceremonyID,
		CommandID:               "replay-after-prizegiving-end",
		Action:                  programcontrol.ResultReplayReveal,
		Item:                    secondRevealed.State.Channel.Output,
		ExpectedProgramRevision: secondRevealed.State.Channel.Revision,
		ExpectedControlRevision: secondRevealed.State.ControlRevision,
	}
	for attempt := range 2 {
		_, err = programService.ActOnResult(t.Context(), actor, delayedReplay)
		if !errors.Is(err, programcontrol.ErrPrizegivingNotLive) ||
			!command.Recorded(err) || command.Replayed(err) != (attempt == 1) {
			t.Fatalf("Replay after the Ceremony End, attempt %d = %v, want a recorded refusal", attempt, err)
		}
	}
	afterEnd, err := programService.Current(t.Context(), actor, eventID, ceremonyID)
	if err != nil ||
		afterEnd.Channel.Revision != secondRevealed.State.Channel.Revision ||
		afterEnd.Channel.Output.Result == nil ||
		afterEnd.Channel.Output.Result.Replay {
		t.Fatalf("Program Output after the delayed Replay = %+v, %v", afterEnd, err)
	}
	finalPublication, err := storage.LoadResultsPublication(
		systemactor.NewContext(t.Context(), systemactor.HostMaintenance),
		eventID,
		store.ResultsPublicationPrizegiving,
		ceremonyID,
	)
	if err != nil ||
		finalPublication.Revision != 3 ||
		finalPublication.Status != store.ResultsPublicationFinal ||
		len(finalPublication.Items) != 2 {
		t.Fatalf("Publication after Ceremony End = %+v, %v", finalPublication, err)
	}
}

type prizegivingApplicationTestControl struct {
	restart func() *store.SQLite
	// setActiveEvent sets the Active Event in the database file directly.
	setActiveEvent func(eventID any)
	// hostReceipts counts the Command Receipts of host passes in the
	// database file directly.
	hostReceipts func() int
}

func openPrizegivingApplicationTest(
	t *testing.T,
) (*store.SQLite, auth.Account, int, prizegivingApplicationTestControl) {
	t.Helper()
	dataDir := t.TempDir()
	if err := store.Initialize(systemactor.NewContext(t.Context(), systemactor.HostMaintenance), dataDir); err != nil {
		t.Fatalf("initialize storage: %v", err)
	}
	storage, err := store.Open(systemactor.NewContext(t.Context(), systemactor.HostMaintenance), dataDir)
	if err != nil {
		t.Fatalf("open storage: %v", err)
	}
	currentStorage := storage
	t.Cleanup(func() {
		if closeErr := currentStorage.Close(); closeErr != nil {
			t.Errorf("close storage: %v", closeErr)
		}
	})
	restart := func() *store.SQLite {
		t.Helper()
		if closeErr := currentStorage.Close(); closeErr != nil {
			t.Fatalf("close storage for restart: %v", closeErr)
		}
		currentStorage, err = store.Open(systemactor.NewContext(t.Context(), systemactor.HostMaintenance), dataDir)
		if err != nil {
			t.Fatalf("reopen storage after restart: %v", err)
		}
		return currentStorage
	}
	now := time.Date(2026, 8, 1, 10, 0, 0, 0, time.UTC)
	bootstrapHash := strings.Repeat("b", 64)
	if err = storage.IssueBootstrap(
		systemactor.NewContext(t.Context(), systemactor.HostMaintenance),
		bootstrapHash,
		now,
		now.Add(time.Hour),
	); err != nil {
		t.Fatalf("issue bootstrap: %v", err)
	}
	sessionToken := base64.RawURLEncoding.EncodeToString(
		bytes.Repeat([]byte("s"), 32),
	)
	sessionDigest := sha256.Sum256([]byte(sessionToken))
	created, err := storage.BootstrapAdministrator(
		systemactor.NewContext(t.Context(), systemactor.HostMaintenance),
		store.BootstrapAdministratorParams{
			BootstrapHash: bootstrapHash,
			Name:          "Producer", NormalizedName: "producer",
			PasswordHash: "test-password-hash",
			SessionHash:  fmt.Sprintf("%x", sessionDigest), SessionCrew: true,
			Now: now, SessionExpiry: now.Add(time.Hour),
		},
	)
	if err != nil {
		t.Fatalf("bootstrap Administrator: %v", err)
	}
	administrator := auth.Account{
		ID: created.ID, Name: created.Name, Administrator: true,
	}
	eventService, err := events.New(storage, func() time.Time { return now }, nil, nil)
	if err != nil {
		t.Fatalf("create Event service: %v", err)
	}
	event, err := eventService.Create(
		t.Context(),
		administrator,
		events.CreateInput{
			Name: "Revision 2026", PlannedStartDate: "2026-08-21",
			PlannedEndDate: "2026-08-23", Timezone: "Europe/Berlin",
			EventLocale: "de-DE", EventDayBoundary: "06:00",
			CommandID: "create-event-for-prizegiving",
		},
	)
	if err != nil {
		t.Fatalf("create Event: %v", err)
	}
	if _, err = eventService.GrantEventAccess(
		t.Context(),
		administrator,
		event.ID,
		administrator.ID,
		"Producer",
		"grant-prizegiving-producer",
	); err != nil {
		t.Fatalf("grant Producer: %v", err)
	}
	administrator.EventRoles = map[int]viewer.Role{event.ID: viewer.Producer}
	withDatabase := func(use func(*sql.DB)) {
		t.Helper()
		database, openErr := sql.Open(
			"sqlite",
			"file:"+filepath.Join(dataDir, "beamers.db")+"?mode=rw&_pragma=busy_timeout(5000)",
		)
		if openErr != nil {
			t.Fatalf("open raw SQLite database: %v", openErr)
		}
		defer func() {
			if closeErr := database.Close(); closeErr != nil {
				t.Errorf("close raw SQLite database: %v", closeErr)
			}
		}()
		use(database)
	}
	setActiveEvent := func(eventID any) {
		t.Helper()
		withDatabase(func(database *sql.DB) {
			if _, execErr := database.ExecContext(
				t.Context(), `UPDATE installations SET active_event_id = ?`, eventID,
			); execErr != nil {
				t.Fatalf("set Active Event: %v", execErr)
			}
		})
	}
	hostReceipts := func() int {
		t.Helper()
		var count int
		withDatabase(func(database *sql.DB) {
			if scanErr := database.QueryRowContext(t.Context(),
				`SELECT count(*) FROM command_receipts WHERE action = 'CompleteTimedResultReveal'
				 AND actor_kind = 'Host' AND actor_host_user = 'server'`,
			).Scan(&count); scanErr != nil {
				t.Fatalf("count host receipts: %v", scanErr)
			}
		})
		return count
	}
	return storage, administrator, event.ID, prizegivingApplicationTestControl{
		restart: restart, setActiveEvent: setActiveEvent, hostReceipts: hostReceipts,
	}
}

func publishPrizegivingSessions(
	t *testing.T,
	storage *store.SQLite,
	actor auth.Account,
	eventID int,
	now func() time.Time,
) (int, int) {
	t.Helper()
	commands, err := rundown.NewCommands(storage, now, nil, nil)
	if err != nil {
		t.Fatalf("create Rundown commands: %v", err)
	}
	queries, err := rundown.NewQueries(storage, nil)
	if err != nil {
		t.Fatalf("create Rundown queries: %v", err)
	}
	start := time.Date(2026, 8, 21, 10, 0, 0, 0, time.UTC)
	edited, err := commands.EditDraft(t.Context(), actor, rundown.EditDraftInput{
		EventID: eventID, CommandID: "create-prizegiving-sessions",
		Locations: []rundown.LocationDraftInput{{Ref: "main", Name: "Main Hall"}},
		Lanes: []rundown.LaneDraftInput{{
			Ref: "main-lane", Name: "Main Lane",
			Location: rundown.TargetRef{Ref: "main"},
		}},
		Sessions: []rundown.SessionDraftInput{
			{
				Ref: "competition", Title: "Final",
				Type:               rundown.SessionCompetition,
				AudienceVisibility: rundown.AudiencePublic,
				PlannedStart:       start, PlannedEnd: start.Add(time.Hour),
				TimingPolicy:    rundown.TimingFixedEnd,
				MinimumDuration: 30 * time.Minute,
				StartBoundary:   rundown.BoundaryHard, EndBoundary: rundown.BoundarySoft,
				SubmissionDeadline: start.Add(-time.Hour),
				Lanes:              []rundown.TargetRef{{Ref: "main-lane"}},
			},
			{
				Ref: "ceremony", Title: "Prizegiving",
				Type:               rundown.SessionCeremony,
				AudienceVisibility: rundown.AudiencePublic,
				PlannedStart:       start.Add(2 * time.Hour),
				PlannedEnd:         start.Add(3 * time.Hour),
				TimingPolicy:       rundown.TimingFixedEnd,
				MinimumDuration:    30 * time.Minute,
				StartBoundary:      rundown.BoundaryHard, EndBoundary: rundown.BoundarySoft,
				Lanes: []rundown.TargetRef{{Ref: "main-lane"}},
			},
		},
	})
	if err != nil {
		t.Fatalf("create Prizegiving sessions: %v", err)
	}
	changeIDs := make([]int, 0, len(edited.Changes))
	for _, change := range edited.Changes {
		changeIDs = append(changeIDs, change.ID)
	}
	preview, err := queries.PublishPreview(
		t.Context(),
		actor,
		rundown.PublishPreviewInput{EventID: eventID, ChangeIDs: changeIDs},
	)
	if err != nil {
		t.Fatalf("preview Prizegiving sessions: %v", err)
	}
	if _, err = commands.Publish(t.Context(), actor, rundown.PublishInput{
		EventID: eventID, CommandID: "publish-prizegiving-sessions",
		Confirmation: rundown.PublishConfirmation{
			DraftRevision:     preview.DraftRevision,
			PublishedRevision: preview.PublishedRevision,
			ChangeIDs:         preview.ChangeIDs, Fingerprint: preview.Fingerprint,
		},
	}); err != nil {
		t.Fatalf("publish Prizegiving sessions: %v", err)
	}
	crew, err := queries.CrewRundown(t.Context(), actor, eventID)
	if err != nil {
		t.Fatalf("load Prizegiving sessions: %v", err)
	}
	var ceremonyID, competitionID int
	for _, session := range crew.Sessions {
		switch session.Title {
		case "Prizegiving":
			ceremonyID = session.ID
		case "Final":
			competitionID = session.ID
		}
	}
	if ceremonyID == 0 || competitionID == 0 {
		t.Fatalf("published Prizegiving sessions = %+v", crew.Sessions)
	}
	return ceremonyID, competitionID
}
