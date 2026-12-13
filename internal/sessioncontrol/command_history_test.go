package sessioncontrol_test

import (
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/dotwaffle/beamers/internal/competition"
	"github.com/dotwaffle/beamers/internal/results"
	"github.com/dotwaffle/beamers/internal/rundown"
	"github.com/dotwaffle/beamers/internal/sessioncontrol"
	"github.com/dotwaffle/beamers/internal/store"
	"github.com/dotwaffle/beamers/internal/viewer"
)

// TestSessionCommandsReplayExactRetriesAndKeepRunHistory pins that an
// exact retry of Start, Correct Live Details, Adjust Target, Cancel and
// Reinstate returns the first result from its Command Receipt. Each retry
// comes from an actor without Event authority, so a second decision would
// fail. It also pins that a reused Command ID with other input is refused,
// that a Run keeps the Published snapshot of the Session after a
// correction, and that a Cancellation links to the Run it ends. The
// Operations forms answer with a redirect, so it also pins the results
// that no page shows: the Forecast End and changes of Adjust Target, the
// current and proposed placement and changes of a Reinstate preview, and
// the previous Forecast Start of Reinstate.
func TestSessionCommandsReplayExactRetriesAndKeepRunHistory(t *testing.T) {
	storage, producer, eventID := openSessionControlTest(t)
	sessions := publishSessionControlRundown(t, storage, producer, eventID)
	lanes := sessionControlLanes(t, storage, producer, eventID)
	activateSessionControlEvent(t, storage, producer, eventID)
	service := newSessionControlService(t, storage)
	primary := sessions["primary"]
	revoked := producer
	revoked.Administrator = false
	revoked.EventRoles = map[int]viewer.Role{}
	requireReplay := func(name string, first, retried any, retryErr error) {
		t.Helper()
		if retryErr != nil {
			t.Fatalf("retry %s: %v", name, retryErr)
		}
		if !reflect.DeepEqual(retried, first) {
			t.Errorf("retry %s = %+v, want %+v", name, retried, first)
		}
	}

	startInput := sessioncontrol.StartInput{EventID: eventID, SessionID: primary, CommandID: "start-primary"}
	started, err := service.Start(t.Context(), producer, startInput)
	if err != nil {
		t.Fatalf("start the primary Session: %v", err)
	}
	retriedStart, err := service.Start(t.Context(), revoked, startInput)
	requireReplay("Start", started, retriedStart, err)
	conflicting := startInput
	conflicting.ExpectedLiveStateRevision = started.LiveStateRevision
	if _, err = service.Start(t.Context(), producer, conflicting); !errors.Is(err, sessioncontrol.ErrCommandConflict) {
		t.Errorf("reused Start Command ID with other input = %v, want %v", err, sessioncontrol.ErrCommandConflict)
	}

	correctInput := sessioncontrol.CorrectLiveDetailsInput{
		EventID: eventID, SessionID: primary, CommandID: "correct-primary",
		ExpectedLiveStateRevision: started.LiveStateRevision, Confirmed: true,
		Title: "Corrected Primary", UpdateFields: []string{"title"},
	}
	corrected, err := service.CorrectLiveDetails(t.Context(), producer, correctInput)
	if err != nil {
		t.Fatalf("correct the Live title: %v", err)
	}
	retriedCorrection, err := service.CorrectLiveDetails(t.Context(), revoked, correctInput)
	requireReplay("Correct Live Details", corrected, retriedCorrection, err)

	adjustment := sessioncontrol.TargetAdjustment{Duration: 5 * time.Minute}
	targetPreview, err := service.PreviewAdjustTarget(t.Context(), producer, sessioncontrol.PreviewAdjustTargetInput{
		EventID: eventID, SessionID: primary, Adjustment: adjustment,
	})
	if err != nil {
		t.Fatalf("preview Adjust Target: %v", err)
	}
	// The Event keeps the default presets, and the preview offers them.
	if want := []time.Duration{-5 * time.Minute, 5 * time.Minute, 10 * time.Minute}; !slices.Equal(
		targetPreview.ConfiguredPresets, want,
	) {
		t.Errorf("Adjust Target preview presets = %v, want the configured %v", targetPreview.ConfiguredPresets, want)
	}
	adjustInput := sessioncontrol.AdjustTargetInput{
		EventID: eventID, SessionID: primary, CommandID: "adjust-primary",
		ExpectedLiveStateRevision: corrected.State.LiveStateRevision, Adjustment: adjustment,
		PreviewFingerprint: targetPreview.Fingerprint, Confirmed: true,
		HardBoundaryConfirmed: targetPreview.RequiresHardBoundaryConfirmation,
	}
	adjusted, err := service.AdjustTarget(t.Context(), producer, adjustInput)
	if err != nil {
		t.Fatalf("Adjust Target: %v", err)
	}
	if !adjusted.ForecastEnd.Equal(targetPreview.ProposedTarget) ||
		len(adjusted.Changes) != len(targetPreview.Effects)+1 ||
		!slices.ContainsFunc(adjusted.Changes, func(change sessioncontrol.ForecastChange) bool {
			return change.SessionID == primary && change.ForecastEnd.Equal(targetPreview.ProposedTarget)
		}) {
		t.Errorf("Adjust Target = Forecast End %v, changes %+v, want the proposed target %v and one change per effect and the Session",
			adjusted.ForecastEnd, adjusted.Changes, targetPreview.ProposedTarget)
	}
	retriedAdjustment, err := service.AdjustTarget(t.Context(), revoked, adjustInput)
	requireReplay("Adjust Target", adjusted, retriedAdjustment, err)

	cancelInput := sessioncontrol.CancelInput{
		EventID: eventID, SessionID: primary, CommandID: "cancel-primary",
		ExpectedLiveStateRevision: adjusted.State.LiveStateRevision, Confirmed: true,
		PublicCancellationMessage: "Power failure.",
	}
	canceled, err := service.Cancel(t.Context(), producer, cancelInput)
	if err != nil {
		t.Fatalf("cancel the Live Session: %v", err)
	}
	retriedCancel, err := service.Cancel(t.Context(), revoked, cancelInput)
	requireReplay("Cancel", canceled, retriedCancel, err)

	forecastStart := time.Date(2026, 8, 21, 20, 0, 0, 0, time.UTC)
	reinstateInput := sessioncontrol.ReinstateInput{
		EventID: eventID, SessionID: primary, CommandID: "reinstate-primary",
		ExpectedLiveStateRevision: canceled.LiveStateRevision, ForecastStart: forecastStart,
		LaneIDs: []int{lanes["B"]}, LocationIDs: []int{lanes["hall-b"]}, Confirmed: true,
	}
	emptyFingerprint := reinstateInput
	emptyFingerprint.CommandID = "reinstate-without-preview"
	if _, err = service.Reinstate(t.Context(), producer, emptyFingerprint); !errors.Is(err, sessioncontrol.ErrReinstatePreviewStale) {
		t.Errorf("Reinstate without a preview fingerprint = %v, want %v", err, sessioncontrol.ErrReinstatePreviewStale)
	}
	reinstatePreview, err := service.PreviewReinstate(t.Context(), producer, sessioncontrol.PreviewReinstateInput{
		EventID: eventID, SessionID: primary, ForecastStart: forecastStart,
		LaneIDs: reinstateInput.LaneIDs, LocationIDs: reinstateInput.LocationIDs,
	})
	if err != nil {
		t.Fatalf("preview Reinstate: %v", err)
	}
	if !slices.Equal(reinstatePreview.CurrentLaneIDs, []int{lanes["A"]}) ||
		!slices.Equal(reinstatePreview.ProposedLaneIDs, []int{lanes["B"]}) ||
		!slices.Equal(reinstatePreview.CurrentLocationIDs, []int{lanes["hall-a"]}) ||
		!slices.Equal(reinstatePreview.ProposedLocationIDs, []int{lanes["hall-b"]}) ||
		len(reinstatePreview.Changes) != 1 || reinstatePreview.Changes[0].SessionID != primary ||
		!reinstatePreview.Changes[0].ForecastStart.Equal(forecastStart) {
		t.Errorf("Reinstate preview = %+v, want the move from Lane A in Hall A to Lane B in Hall B at %v",
			reinstatePreview, forecastStart)
	}
	reinstateInput.PreviewFingerprint = reinstatePreview.Fingerprint
	reinstateInput.HardBoundaryConfirmed = reinstatePreview.RequiresHardBoundaryConfirmation
	reinstated, err := service.Reinstate(t.Context(), producer, reinstateInput)
	if err != nil {
		t.Fatalf("Reinstate: %v", err)
	}
	if reinstated.State.Lifecycle != "Scheduled" || !reinstated.PreviousForecastStart.Equal(started.ActualStart) {
		t.Errorf("Reinstate = %+v, want a Scheduled Session whose previous Forecast Start is the Actual Start %v",
			reinstated, started.ActualStart)
	}
	retriedReinstate, err := service.Reinstate(t.Context(), revoked, reinstateInput)
	requireReplay("Reinstate", reinstated, retriedReinstate, err)

	history, err := service.History(t.Context(), producer, eventID, primary)
	if err != nil {
		t.Fatalf("read the Session history: %v", err)
	}
	if len(history.Runs) != 1 || len(history.Cancellations) != 1 {
		t.Fatalf("Session history = %d Runs and %d Cancellations, want one of each", len(history.Runs), len(history.Cancellations))
	}
	run, cancellation := history.Runs[0], history.Cancellations[0]
	if run.ID != started.SessionRunID || run.Outcome != "Canceled" || run.ActualEnd == nil {
		t.Errorf("Run = ID %d outcome %q end %v, want Run %d Canceled with an Actual End",
			run.ID, run.Outcome, run.ActualEnd, started.SessionRunID)
	}
	if !run.TargetAdjustedAt.Equal(adjusted.AdjustedAt) {
		t.Errorf("Run Target adjusted at %s, want %s", run.TargetAdjustedAt, adjusted.AdjustedAt)
	}
	if cancellation.SessionRunID == nil || *cancellation.SessionRunID != run.ID ||
		cancellation.PublicCancellationMessage != "Power failure." {
		t.Errorf("Cancellation = Run %v message %q, want Run %d and the public message",
			cancellation.SessionRunID, cancellation.PublicCancellationMessage, run.ID)
	}
	plannedStart := time.Date(2026, 8, 21, 12, 0, 0, 0, time.UTC)
	want := sessioncontrol.RunSnapshot{
		PublishedRevision: 1, Title: "Primary", Type: string(rundown.SessionPresentation),
		PlannedStart: plannedStart, PlannedEnd: plannedStart.Add(time.Hour),
		TimingPolicy: string(rundown.TimingFixedEnd), MinimumDurationSeconds: 600,
		StartBoundary: string(rundown.BoundaryHard), EndBoundary: string(rundown.BoundarySoft),
		LaneIDs: []int{lanes["A"]}, LocationIDs: []int{lanes["hall-a"]},
	}
	got := run.Snapshot
	got.PlannedStart, got.PlannedEnd = got.PlannedStart.UTC(), got.PlannedEnd.UTC()
	if len(got.TrackIDs) == 0 {
		got.TrackIDs = nil
	}
	if len(got.LockedEntryOrderIDs) == 0 {
		got.LockedEntryOrderIDs = nil
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Run snapshot = %+v, want %+v", got, want)
	}
	if len(run.Amendments) != 1 || run.Amendments[0].ID != corrected.AmendmentID ||
		run.Amendments[0].Details.Title != "Corrected Primary" {
		t.Errorf("Run amendments = %+v, want amendment %d with the corrected title", run.Amendments, corrected.AmendmentID)
	}
}

// TestCancelOfAScheduledSessionHasNoRun pins that a Cancellation of a
// Session that never started links to no Run.
func TestCancelOfAScheduledSessionHasNoRun(t *testing.T) {
	storage, producer, eventID := openSessionControlTest(t)
	cancelable := publishSessionControlRundown(t, storage, producer, eventID)["cancelable"]
	activateSessionControlEvent(t, storage, producer, eventID)
	service := newSessionControlService(t, storage)
	canceled, err := service.Cancel(t.Context(), producer, sessioncontrol.CancelInput{
		EventID: eventID, SessionID: cancelable, CommandID: "cancel-scheduled",
		Confirmed: true, PublicCancellationMessage: "Speaker travel was disrupted.", CrewNotes: "Rebook the room.",
	})
	if err != nil || canceled.Lifecycle != "Canceled" || canceled.SessionRunID != 0 {
		t.Fatalf("cancel the Scheduled Session = %+v, %v", canceled, err)
	}
	history, err := service.History(t.Context(), producer, eventID, cancelable)
	if err != nil {
		t.Fatalf("read the Session history: %v", err)
	}
	if len(history.Runs) != 0 || len(history.Cancellations) != 1 || history.Cancellations[0].SessionRunID != nil ||
		history.Cancellations[0].PublicCancellationMessage != "Speaker travel was disrupted." ||
		history.Cancellations[0].CrewNotes != "Rebook the room." {
		t.Errorf("Session history = %+v, want one Cancellation without a Run", history)
	}
}

// TestOrdinaryPublishCannotAlterALiveSession pins that the Publish preview
// of a Draft change to a Live Session, or to its Lane, fails, and that a
// change to a Lane that no Live Session uses does not.
func TestOrdinaryPublishCannotAlterALiveSession(t *testing.T) {
	storage, producer, eventID := openSessionControlTest(t)
	primary := publishSessionControlRundown(t, storage, producer, eventID)["primary"]
	lanes := sessionControlLanes(t, storage, producer, eventID)
	activateSessionControlEvent(t, storage, producer, eventID)
	service := newSessionControlService(t, storage)
	if _, err := service.Start(t.Context(), producer, sessioncontrol.StartInput{
		EventID: eventID, SessionID: primary, CommandID: "start-primary",
	}); err != nil {
		t.Fatalf("start the primary Session: %v", err)
	}
	commands, err := rundown.NewCommands(storage, time.Now, nil, nil)
	if err != nil {
		t.Fatalf("create Rundown commands: %v", err)
	}
	queries, err := rundown.NewQueries(storage, nil)
	if err != nil {
		t.Fatalf("create Rundown queries: %v", err)
	}
	previewFailures := func(name string, input rundown.EditDraftInput) []string {
		t.Helper()
		draft, draftErr := queries.DraftRundown(t.Context(), producer, eventID)
		if draftErr != nil {
			t.Fatalf("%s: read Draft: %v", name, draftErr)
		}
		input.EventID, input.CommandID, input.ExpectedDraftRevision = eventID, name, draft.DraftRevision
		edited, editErr := commands.EditDraft(t.Context(), producer, input)
		if editErr != nil || len(edited.Changes) != 1 {
			t.Fatalf("%s: edit the Draft = %+v, %v", name, edited, editErr)
		}
		preview, previewErr := queries.PublishPreview(t.Context(), producer, rundown.PublishPreviewInput{
			EventID: eventID, ChangeIDs: []int{edited.Changes[0].ID},
		})
		if previewErr != nil {
			t.Fatalf("%s: preview the Publish: %v", name, previewErr)
		}
		return preview.ValidationFailures
	}
	live := func(failures []string) bool {
		return len(failures) == 1 && strings.Contains(failures[0], "currently Live Session")
	}

	if failures := previewFailures("retitle-live-session", rundown.EditDraftInput{Sessions: []rundown.SessionDraftInput{{
		ID: primary, Title: "Draft Must Not Reach Live", UpdateFields: []string{"title"},
	}}}); !live(failures) {
		t.Errorf("Publish preview of a Live Session title = %q, want the Live Session refusal", failures)
	}
	if failures := previewFailures("rename-live-lane", rundown.EditDraftInput{Lanes: []rundown.LaneDraftInput{{
		ID: lanes["A"], Name: "Renamed Live Lane", UpdateFields: []string{"name"},
	}}}); !live(failures) {
		t.Errorf("Publish preview of a Live Session Lane name = %q, want the Live Session refusal", failures)
	}
	if failures := previewFailures("rename-idle-lane", rundown.EditDraftInput{Lanes: []rundown.LaneDraftInput{{
		ID: lanes["B"], Name: "Renamed Idle Lane", UpdateFields: []string{"name"},
	}}}); len(failures) != 0 {
		t.Errorf("Publish preview of an idle Lane name = %q, want none", failures)
	}
	crew, err := queries.CrewRundown(t.Context(), producer, eventID)
	if err != nil {
		t.Fatalf("read the Published Rundown: %v", err)
	}
	if index := slices.IndexFunc(crew.Sessions, func(session rundown.CrewSession) bool { return session.ID == primary }); index < 0 ||
		crew.Sessions[index].Title != "Primary" {
		t.Errorf("Published Sessions = %+v, want the Live Session unchanged", crew.Sessions)
	}
}

// TestStartRefusesAnUnreadyCompetition pins that Start of a Competition
// whose Entry has no File Delivery is refused by the Competition preflight
// with the blocker code and leaves the Session with no Run.
func TestStartRefusesAnUnreadyCompetition(t *testing.T) {
	storage, producer, eventID := openSessionControlTest(t)
	publishSessionControlRundown(t, storage, producer, eventID)
	lanes := sessionControlLanes(t, storage, producer, eventID)
	commands, err := rundown.NewCommands(storage, time.Now, nil, nil)
	if err != nil {
		t.Fatalf("create Rundown commands: %v", err)
	}
	queries, err := rundown.NewQueries(storage, nil)
	if err != nil {
		t.Fatalf("create Rundown queries: %v", err)
	}
	draft, err := queries.DraftRundown(t.Context(), producer, eventID)
	if err != nil {
		t.Fatalf("read Draft: %v", err)
	}
	start := time.Date(2026, 8, 21, 22, 0, 0, 0, time.UTC)
	edited, err := commands.EditDraft(t.Context(), producer, rundown.EditDraftInput{
		EventID: eventID, CommandID: "create-competition", ExpectedDraftRevision: draft.DraftRevision,
		Sessions: []rundown.SessionDraftInput{{
			Ref: "competition", Title: "Competition", Type: rundown.SessionCompetition,
			AudienceVisibility: rundown.AudiencePublic, PlannedStart: start, PlannedEnd: start.Add(time.Hour),
			TimingPolicy: rundown.TimingFixedEnd, MinimumDuration: 10 * time.Minute,
			StartBoundary: rundown.BoundarySoft, EndBoundary: rundown.BoundarySoft,
			SubmissionDeadline: start.Add(-time.Hour),
			Lanes:              []rundown.TargetRef{{ID: lanes["B"]}}, Locations: []rundown.TargetRef{{ID: lanes["hall-b"]}},
		}},
	})
	if err != nil {
		t.Fatalf("create the Competition Session: %v", err)
	}
	preview, err := queries.PublishPreview(t.Context(), producer, rundown.PublishPreviewInput{EventID: eventID})
	if err != nil || len(preview.ValidationFailures) != 0 {
		t.Fatalf("preview the Competition Publish = %+v, %v", preview, err)
	}
	if _, err = commands.Publish(t.Context(), producer, rundown.PublishInput{
		EventID: eventID, CommandID: "publish-competition",
		Confirmation: rundown.PublishConfirmation{
			DraftRevision: preview.DraftRevision, PublishedRevision: preview.PublishedRevision,
			ChangeIDs: preview.ChangeIDs, Fingerprint: preview.Fingerprint,
		},
	}); err != nil {
		t.Fatalf("publish the Competition Session: %v", err)
	}
	competitionID := edited.Changes[0].TargetID
	entries, err := competition.New(storage, func() time.Time { return start.Add(-2 * time.Hour) }, nil, nil)
	if err != nil {
		t.Fatalf("create Competition service: %v", err)
	}
	if _, err = entries.CreateEntry(t.Context(), producer, competition.CreateEntryInput{
		EventID: eventID, SessionID: competitionID, CommandID: "create-entry", Name: "Aurora",
	}); err != nil {
		t.Fatalf("create Entry: %v", err)
	}
	activateSessionControlEvent(t, storage, producer, eventID)
	service := newSessionControlService(t, storage)
	if _, err = service.Start(t.Context(), producer, sessioncontrol.StartInput{
		EventID: eventID, SessionID: competitionID, CommandID: "start-unready-competition",
	}); !errors.Is(err, sessioncontrol.ErrCompetitionPreflightBlocked) {
		t.Fatalf("Start of an unready Competition = %v, want %v", err, sessioncontrol.ErrCompetitionPreflightBlocked)
	}
	var blocked *store.CompetitionPreflightBlockedError
	if !errors.As(err, &blocked) || len(blocked.Blockers) != 1 || blocked.Blockers[0].Code != "missing_file_delivery" {
		t.Errorf("Start refusal = %v, want one missing_file_delivery blocker", err)
	}
	history, err := service.History(t.Context(), producer, eventID, competitionID)
	if err != nil || len(history.Runs) != 0 {
		t.Errorf("Competition history after the refused Start = %+v, %v, want no Run", history, err)
	}
}

// TestRunHistoryKeepsSubSecondTiming pins that End returns the clock as
// the Actual End, and that the Run history gives the stored Actual Start,
// Target adjustment time and Actual End with their sub-second part, which
// the capacity soak and the public schedule tests read from the Run
// history panel.
func TestRunHistoryKeepsSubSecondTiming(t *testing.T) {
	storage, producer, eventID := openSessionControlTest(t)
	sessions := publishSessionControlRundown(t, storage, producer, eventID)
	activateSessionControlEvent(t, storage, producer, eventID)
	primary := sessions["primary"]
	now := time.Date(2026, 8, 20, 12, 0, 0, 123456789, time.UTC)
	publications, err := results.New(storage, func() time.Time { return now }, nil)
	if err != nil {
		t.Fatalf("create Results service: %v", err)
	}
	service, err := sessioncontrol.New(storage, publications, func() time.Time { return now }, nil, nil)
	if err != nil {
		t.Fatalf("create Session Control service: %v", err)
	}
	started, err := service.Start(t.Context(), producer, sessioncontrol.StartInput{
		EventID: eventID, SessionID: primary, CommandID: "start-sub-second",
	})
	if err != nil {
		t.Fatalf("start the primary Session: %v", err)
	}
	now = now.Add(1500 * time.Millisecond)
	adjustment := sessioncontrol.TargetAdjustment{Duration: time.Minute}
	preview, err := service.PreviewAdjustTarget(t.Context(), producer, sessioncontrol.PreviewAdjustTargetInput{
		EventID: eventID, SessionID: primary, Adjustment: adjustment,
	})
	if err != nil {
		t.Fatalf("preview Adjust Target: %v", err)
	}
	adjusted, err := service.AdjustTarget(t.Context(), producer, sessioncontrol.AdjustTargetInput{
		EventID: eventID, SessionID: primary, CommandID: "adjust-sub-second",
		ExpectedLiveStateRevision: started.LiveStateRevision, Adjustment: adjustment,
		PreviewFingerprint: preview.Fingerprint, Confirmed: true,
		HardBoundaryConfirmed: preview.RequiresHardBoundaryConfirmation,
	})
	if err != nil {
		t.Fatalf("Adjust Target: %v", err)
	}
	adjustedAt := now
	now = now.Add(2250 * time.Millisecond)
	ended, err := service.End(t.Context(), producer, sessioncontrol.EndInput{
		EventID: eventID, SessionID: primary, CommandID: "end-sub-second",
		ExpectedLiveStateRevision: adjusted.State.LiveStateRevision,
	})
	if err != nil {
		t.Fatalf("end the primary Session: %v", err)
	}
	if ended.ActualEnd == nil || !ended.ActualEnd.Equal(now) {
		t.Errorf("End Actual End = %v, want the clock %s", ended.ActualEnd, now)
	}
	history, err := service.History(t.Context(), producer, eventID, primary)
	if err != nil || len(history.Runs) != 1 {
		t.Fatalf("Session history = %+v, %v", history, err)
	}
	run := history.Runs[0]
	if want := time.Date(2026, 8, 20, 12, 0, 0, 123456789, time.UTC); !run.ActualStart.Equal(want) {
		t.Errorf("Run Actual Start = %s, want %s", run.ActualStart, want)
	}
	if !run.TargetAdjustedAt.Equal(adjustedAt) {
		t.Errorf("Run Target adjusted at = %s, want %s", run.TargetAdjustedAt, adjustedAt)
	}
	if run.ActualEnd == nil || !run.ActualEnd.Equal(now) {
		t.Errorf("Run Actual End = %v, want the clock %s", run.ActualEnd, now)
	}
}
