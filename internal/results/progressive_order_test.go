package results_test

import (
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/dotwaffle/beamers/internal/activation"
	"github.com/dotwaffle/beamers/internal/programcontrol"
	"github.com/dotwaffle/beamers/internal/results"
	"github.com/dotwaffle/beamers/internal/sessioncontrol"
	"github.com/dotwaffle/beamers/internal/store"
	"github.com/dotwaffle/beamers/internal/systemactor"
)

// The Results Sequence reveals B first, but the Results Publication Order
// puts A first. Each release and a partial Results Correction keep the
// locked position of each item, and the next Reveal appends A.
func TestProgressivePublicationKeepsLockedPositions(t *testing.T) {
	t.Parallel()
	storage, actor, eventID, _ := openPrizegivingApplicationTest(t)
	nowValue := time.Date(2026, 8, 21, 14, 0, 0, 0, time.UTC)
	now := func() time.Time { return nowValue }
	ceremonyID, competitionID := publishPrizegivingSessions(
		t, storage, actor, eventID, now,
	)
	service, err := results.New(storage, now, nil)
	if err != nil {
		t.Fatalf("create Results service: %v", err)
	}
	if _, err = service.DesignatePrizegiving(
		t.Context(), actor,
		results.DesignatePrizegivingInput{
			EventID: eventID, CeremonySessionID: ceremonyID,
			CommandID: "designate-f2",
		},
	); err != nil {
		t.Fatalf("designate Prizegiving: %v", err)
	}
	draft, err := service.Save(t.Context(), actor, results.SaveInput{
		EventID: eventID, SessionID: competitionID,
		CommandID: "save-f2-results", Disposition: results.Publish,
		Score: results.ScorePolicy{Type: results.None},
	})
	if err != nil {
		t.Fatalf("save Results: %v", err)
	}
	draft, err = service.SaveCompetitionAwards(
		t.Context(), actor,
		results.SaveCompetitionAwardsInput{
			EventID: eventID, SessionID: competitionID,
			CommandID: "save-f2-award", ExpectedRevision: draft.Revision,
			Awards: []results.Award{{
				Key: "jury", Name: "Jury Award", Promoted: true,
				DisplayOrder: 1,
				Recipients:   []results.AwardRecipient{{DisplayName: "Team One"}},
			}},
		},
	)
	if err != nil {
		t.Fatalf("save Competition Award: %v", err)
	}
	if _, err = service.MarkReady(
		t.Context(), actor,
		results.MarkReadyInput{
			EventID: eventID, SessionID: competitionID,
			CommandID: "ready-f2-results", ExpectedRevision: draft.Revision,
		},
	); err != nil {
		t.Fatalf("mark Results Ready: %v", err)
	}
	// B is first in the Sequence and second in the publication order.
	itemB := results.ResultItem{
		Kind: results.ResultItemCompetition, CompetitionSessionID: competitionID,
		DisplayOrder: 1, RevealMethod: results.RevealStatic,
	}
	itemA := results.ResultItem{
		Kind:                 results.ResultItemCompetitionAward,
		CompetitionSessionID: competitionID, AwardKey: "jury",
		DisplayOrder: 2, RevealMethod: results.RevealStatic,
	}
	plan, err := service.SavePrizegivingPlan(
		t.Context(), actor,
		results.SavePrizegivingPlanInput{
			EventID: eventID, CeremonySessionID: ceremonyID,
			CommandID:             "save-f2-plan",
			CompetitionSessionIDs: []int{competitionID},
			Sequence:              []results.ResultItem{itemB, itemA},
			PublicationOrder:      []results.ResultItemRef{itemA.Ref(1), itemB.Ref(2)},
			ReleasePolicy:         results.ResultsProgressiveOnReveal,
			Template:              results.TextTemplate{Revision: 1, Source: "{{.EventTitle}}\n"},
		},
	)
	if err != nil {
		t.Fatalf("save Prizegiving plan: %v", err)
	}
	if _, err = service.RunPrizegivingPreflight(
		t.Context(), actor,
		results.RunPrizegivingPreflightInput{
			EventID: eventID, CeremonySessionID: ceremonyID,
			CommandID: "lock-f2-plan", ExpectedRevision: plan.Revision,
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
		t.Context(), actor,
		activation.ActivateInput{
			EventID: eventID, CommandID: "activate-f2-event",
			Confirmation: preflight.Confirmation,
		},
	); err != nil {
		t.Fatalf("activate Event: %v", err)
	}
	sessionService, err := sessioncontrol.New(storage, service, now, func() {}, func() {})
	if err != nil {
		t.Fatalf("create Session control: %v", err)
	}
	if _, err = sessionService.Start(t.Context(), actor, sessioncontrol.StartInput{
		EventID: eventID, SessionID: ceremonyID, CommandID: "start-f2-prizegiving",
	}); err != nil {
		t.Fatalf("start Prizegiving: %v", err)
	}
	programService, err := programcontrol.New(
		storage, service, now, func() {}, func() {}, func() {},
	)
	if err != nil {
		t.Fatalf("create Program control: %v", err)
	}
	claimed, err := programService.Control(
		t.Context(), actor,
		programcontrol.ControlInput{
			EventID: eventID, SessionID: ceremonyID,
			Action: programcontrol.ControlClaim, CommandID: "claim-f2",
		},
	)
	if err != nil {
		t.Fatalf("claim Program Channel: %v", err)
	}
	takenB, err := programService.Take(t.Context(), actor, programcontrol.TakeInput{
		EventID: eventID, SessionID: ceremonyID, CommandID: "take-f2-b",
		ExpectedRevision:        claimed.Channel.Revision,
		ExpectedControlRevision: claimed.ControlRevision,
		Item:                    claimed.Preview,
	})
	if err != nil || takenB.State.Channel.Output.Result == nil ||
		takenB.State.Channel.Output.Result.Ref.AwardKey != "" {
		t.Fatalf("Take B = %+v, %v", takenB, err)
	}
	revealedB, err := programService.ActOnResult(
		t.Context(), actor,
		programcontrol.ResultActionInput{
			EventID: eventID, SessionID: ceremonyID, CommandID: "reveal-f2-b",
			Action:                  programcontrol.ResultReveal,
			Item:                    takenB.State.Channel.Output,
			ExpectedProgramRevision: takenB.State.Channel.Revision,
			ExpectedControlRevision: takenB.State.ControlRevision,
		},
	)
	if err != nil || revealedB.State.Channel.Output.Result.Status != "Revealed" {
		t.Fatalf("Reveal B = %+v, %v", revealedB, err)
	}
	hostCtx := systemactor.NewContext(t.Context(), systemactor.HostMaintenance)
	first, err := storage.LoadResultsPublication(
		hostCtx, eventID, store.ResultsPublicationPrizegiving, ceremonyID,
	)
	if err != nil || first.Revision != 1 ||
		!samePublishedRefs(first.Items, itemB.Ref(2)) {
		t.Fatalf("Publication after Reveal of B = %+v, %v", first, err)
	}
	var model results.PublicResultsPublication
	if err = json.Unmarshal([]byte(first.RenderedJSON), &model); err != nil {
		t.Fatalf("decode Results model: %v", err)
	}
	// A partial Correction with no content change and no reorder. The
	// backstage form sends the published positions.
	correction, err := service.SaveCorrection(
		t.Context(), actor,
		results.SaveCorrectionInput{
			EventID: eventID, Scope: results.PublicationScopePrizegiving,
			ScopeSessionID: ceremonyID, CommandID: "save-f2-correction",
			BasePublicationRevision: first.Revision,
			PublicationOrder:        publishedRefs(first.Items),
			Items:                   model.Items,
			Template:                results.TextTemplate{Revision: first.Template.Revision, Source: first.Template.Source},
			CrewReason:              "Partial correction.",
		},
	)
	if err != nil {
		t.Fatalf("save Results Correction: %v", err)
	}
	correction, err = service.ReviewCorrection(
		t.Context(), actor,
		results.ReviewCorrectionInput{
			EventID: eventID, Scope: results.PublicationScopePrizegiving,
			ScopeSessionID: ceremonyID, CommandID: "review-f2-correction",
			ExpectedRevision: correction.Revision,
		},
	)
	if err != nil {
		t.Fatalf("review Results Correction: %v", err)
	}
	if _, err = service.PublishCorrection(
		t.Context(), actor,
		results.ReviewCorrectionInput{
			EventID: eventID, Scope: results.PublicationScopePrizegiving,
			ScopeSessionID: ceremonyID, CommandID: "publish-f2-correction",
			ExpectedRevision: correction.Revision,
		},
	); err != nil {
		t.Fatalf("publish Results Correction: %v", err)
	}
	corrected, err := storage.LoadResultsPublication(
		hostCtx, eventID, store.ResultsPublicationPrizegiving, ceremonyID,
	)
	if err != nil || corrected.Revision != 2 ||
		!samePublishedRefs(corrected.Items, itemB.Ref(2)) {
		t.Fatalf("Publication after Correction = %+v, %v", corrected, err)
	}

	current, err := programService.Current(t.Context(), actor, eventID, ceremonyID)
	if err != nil {
		t.Fatalf("load Program state: %v", err)
	}
	takenA, err := programService.Take(t.Context(), actor, programcontrol.TakeInput{
		EventID: eventID, SessionID: ceremonyID, CommandID: "take-f2-a",
		ExpectedRevision:        current.Channel.Revision,
		ExpectedControlRevision: current.ControlRevision,
		Item:                    current.Preview,
	})
	if err != nil || takenA.State.Channel.Output.Result == nil ||
		takenA.State.Channel.Output.Result.Ref.AwardKey != "jury" {
		t.Fatalf("Take A = %+v, %v", takenA, err)
	}
	if _, err = programService.ActOnResult(
		t.Context(), actor,
		programcontrol.ResultActionInput{
			EventID: eventID, SessionID: ceremonyID, CommandID: "reveal-f2-a",
			Action:                  programcontrol.ResultReveal,
			Item:                    takenA.State.Channel.Output,
			ExpectedProgramRevision: takenA.State.Channel.Revision,
			ExpectedControlRevision: takenA.State.ControlRevision,
		},
	); err != nil {
		t.Fatalf("Reveal A: %v", err)
	}
	final, err := storage.LoadResultsPublication(
		hostCtx, eventID, store.ResultsPublicationPrizegiving, ceremonyID,
	)
	if err != nil || final.Revision != 3 ||
		!samePublishedRefs(final.Items, itemA.Ref(1), itemB.Ref(2)) {
		t.Fatalf("Publication after Reveal of A = %+v, %v", final, err)
	}
	var finalModel results.PublicResultsPublication
	if err = json.Unmarshal([]byte(final.RenderedJSON), &finalModel); err != nil {
		t.Fatalf("decode final Results model: %v", err)
	}
	if len(finalModel.Items) != 2 ||
		finalModel.Items[0].Award == nil ||
		finalModel.Items[1].Competition == nil {
		t.Fatalf("final Results model items = %+v", finalModel.Items)
	}
}

func publishedRefs(items []store.PrizegivingResultItemRef) []results.ResultItemRef {
	refs := make([]results.ResultItemRef, 0, len(items))
	for _, item := range items {
		refs = append(refs, results.ResultItemRef{
			Kind:                 results.ResultItemKind(item.Kind),
			CompetitionSessionID: item.CompetitionSessionID,
			AwardKey:             item.AwardKey, DisplayOrder: item.DisplayOrder,
		})
	}
	return refs
}

func samePublishedRefs(
	items []store.PrizegivingResultItemRef,
	want ...results.ResultItemRef,
) bool {
	return slices.Equal(publishedRefs(items), want)
}
