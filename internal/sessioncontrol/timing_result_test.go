package sessioncontrol_test

import (
	"maps"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/dotwaffle/beamers/internal/results"
	"github.com/dotwaffle/beamers/internal/sessioncontrol"
)

// TestPullForwardReturnsItsTimingAtFullPrecision pins the preview and the
// result of a Pull Forward after an End at a sub-second instant: the
// rippled Session starts at the exact Actual End, the result names that
// change, and an exact retry returns the same result.
func TestPullForwardReturnsItsTimingAtFullPrecision(t *testing.T) {
	storage, producer, eventID := openSessionControlTest(t)
	sessions := publishSessionControlRundown(t, storage, producer, eventID)
	activateSessionControlEvent(t, storage, producer, eventID)
	now := time.Date(2026, 8, 20, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	publications, err := results.New(storage, clock, nil)
	if err != nil {
		t.Fatalf("create Results service: %v", err)
	}
	service, err := sessioncontrol.New(storage, publications, clock, nil, nil)
	if err != nil {
		t.Fatalf("create Session Control service: %v", err)
	}
	anchor, sibling := sessions["pfAnchor"], sessions["pfSibling"]
	started, err := service.Start(t.Context(), producer, sessioncontrol.StartInput{
		EventID: eventID, SessionID: anchor, CommandID: "start-pf-precision",
	})
	if err != nil {
		t.Fatalf("start the Pull Forward anchor: %v", err)
	}
	now = now.Add(10*time.Minute + 123456789*time.Nanosecond)
	ended, err := service.End(t.Context(), producer, sessioncontrol.EndInput{
		EventID: eventID, SessionID: anchor, CommandID: "end-pf-precision",
		ExpectedLiveStateRevision: started.LiveStateRevision,
	})
	if err != nil || ended.ActualEnd == nil || !ended.ActualEnd.Equal(now) {
		t.Fatalf("End the Pull Forward anchor = %+v, %v; want Actual End %s", ended, err, now)
	}
	actualEnd := *ended.ActualEnd

	preview, err := service.PreviewPullForward(t.Context(), producer, sessioncontrol.PreviewPullForwardInput{
		EventID: eventID, SessionID: anchor,
	})
	if err != nil {
		t.Fatalf("preview Pull Forward: %v", err)
	}
	if preview.Fingerprint == "" || len(preview.Changes) != 1 || len(preview.Effects) != 1 ||
		preview.Changes[0].SessionID != sibling || !preview.Changes[0].ForecastStart.Equal(actualEnd) ||
		preview.Effects[0].SessionID != sibling || !preview.Effects[0].ProposedForecastStart.Equal(actualEnd) {
		t.Fatalf("Pull Forward preview = %+v, want Session %d to start at %s", preview, sibling, actualEnd)
	}
	input := sessioncontrol.PullForwardInput{
		EventID: eventID, SessionID: anchor, CommandID: "pull-forward-precision",
		ExpectedLiveStateRevision: ended.LiveStateRevision,
		PreviewFingerprint:        preview.Fingerprint, Confirmed: true,
	}
	pulled, err := service.PullForward(t.Context(), producer, input)
	if err != nil {
		t.Fatalf("Pull Forward: %v", err)
	}
	if pulled.State.Lifecycle != "Ended" || pulled.State.LiveStateRevision != ended.LiveStateRevision ||
		!reflect.DeepEqual(pulled.Changes, preview.Changes) {
		t.Fatalf("Pull Forward result = %+v, want the Ended anchor at revision %d and changes %+v",
			pulled, ended.LiveStateRevision, preview.Changes)
	}
	retried, err := service.PullForward(t.Context(), producer, input)
	if err != nil || !reflect.DeepEqual(retried, pulled) {
		t.Fatalf("exact Pull Forward retry = %+v, %v; want %+v", retried, err, pulled)
	}
}

// TestAdjustTargetReturnsTheChangesOfItsRipple pins the result of an Adjust
// Target that moves another Session: it names the adjusted Session and the
// rippled sibling with the timing of the preview, and an exact retry
// returns the same result.
func TestAdjustTargetReturnsTheChangesOfItsRipple(t *testing.T) {
	storage, producer, eventID := openSessionControlTest(t)
	sessions := publishSessionControlRundown(t, storage, producer, eventID)
	activateSessionControlEvent(t, storage, producer, eventID)
	service := newSessionControlService(t, storage)
	anchor, sibling := sessions["atAnchor"], sessions["atSibling"]
	started, err := service.Start(t.Context(), producer, sessioncontrol.StartInput{
		EventID: eventID, SessionID: anchor, CommandID: "start-at-ripple",
	})
	if err != nil {
		t.Fatalf("start the Adjust Target anchor: %v", err)
	}
	adjustment := sessioncontrol.TargetAdjustment{Duration: 45 * time.Minute}
	preview, err := service.PreviewAdjustTarget(t.Context(), producer, sessioncontrol.PreviewAdjustTargetInput{
		EventID: eventID, SessionID: anchor, Adjustment: adjustment,
	})
	if err != nil {
		t.Fatalf("preview Adjust Target: %v", err)
	}
	input := sessioncontrol.AdjustTargetInput{
		EventID: eventID, SessionID: anchor, CommandID: "adjust-at-ripple",
		ExpectedLiveStateRevision: started.LiveStateRevision, Adjustment: adjustment,
		PreviewFingerprint: preview.Fingerprint, Confirmed: true,
		HardBoundaryConfirmed: preview.RequiresHardBoundaryConfirmation,
	}
	adjusted, err := service.AdjustTarget(t.Context(), producer, input)
	if err != nil {
		t.Fatalf("Adjust Target: %v", err)
	}
	changed := make(map[int]sessioncontrol.ForecastChange, len(adjusted.Changes))
	for _, change := range adjusted.Changes {
		changed[change.SessionID] = change
	}
	ids := slices.Sorted(maps.Keys(changed))
	if want := slices.Sorted(slices.Values([]int{anchor, sibling})); len(adjusted.Changes) != 2 || !slices.Equal(ids, want) {
		t.Fatalf("Adjust Target changes = %+v, want one change each for Sessions %v", adjusted.Changes, want)
	}
	if got := changed[anchor]; !got.ForecastEnd.Equal(preview.ProposedTarget) || !adjusted.ForecastEnd.Equal(preview.ProposedTarget) {
		t.Errorf("adjusted Session change = %+v, result Forecast End %s; want the proposed target %s",
			got, adjusted.ForecastEnd, preview.ProposedTarget)
	}
	rippled := false
	for _, effect := range preview.Effects {
		got, found := changed[effect.SessionID]
		if !found || !got.ForecastStart.Equal(effect.ProposedForecastStart) || !got.ForecastEnd.Equal(effect.ProposedForecastEnd) {
			t.Errorf("change of Session %d = %+v, want the previewed %s to %s",
				effect.SessionID, got, effect.ProposedForecastStart, effect.ProposedForecastEnd)
		}
		if effect.SessionID == sibling && !effect.ProposedForecastStart.Equal(effect.CurrentForecastStart) {
			rippled = true
		}
	}
	if !rippled {
		t.Errorf("Adjust Target preview effects = %+v, want the sibling Session %d moved", preview.Effects, sibling)
	}
	retried, err := service.AdjustTarget(t.Context(), producer, input)
	if err != nil || !reflect.DeepEqual(retried, adjusted) {
		t.Fatalf("exact Adjust Target retry = %+v, %v; want %+v", retried, err, adjusted)
	}
}
