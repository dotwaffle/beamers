package overrides

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/dotwaffle/beamers/internal/auth"
	"github.com/dotwaffle/beamers/internal/prizegivingtest"
	"github.com/dotwaffle/beamers/internal/store"
	"github.com/dotwaffle/beamers/internal/viewer"
)

// emergencyOperator returns an Operator of the Event of fixture with the
// Emergency Alert capability and a grant on each of groupKeys.
func emergencyOperator(fixture *prizegivingtest.Fixture, groupKeys ...string) auth.Account {
	keys := make(map[string]struct{}, len(groupKeys))
	for _, key := range groupKeys {
		keys[key] = struct{}{}
	}
	return auth.Account{
		ID: fixture.Actor.ID, Name: fixture.Actor.Name,
		EventRoles: map[int]viewer.Role{fixture.EventID: viewer.Operator},
		EventScopes: map[int]viewer.EventScope{fixture.EventID: {
			DisplayGroupKeys: keys,
			Capabilities:     map[viewer.Capability]struct{}{viewer.EmergencyAlert: {}},
		}},
	}
}

// TestRecoveryNoticeNamesAnAlertThatWasNotRecorded accepts a degraded
// Emergency Alert that then loses to a durable refusal, with no clear.
// Displays stop showing it at recovery, so recovery keeps a notice that
// names it. A later recovery with an empty queue keeps the notice, and a
// later recovery that drains a queue replaces it. The notice is not given
// for another Event, to an actor without Emergency Alert authority, or to
// an actor whose scope does not hold the target.
func TestRecoveryNoticeNamesAnAlertThatWasNotRecorded(t *testing.T) {
	fixture := prizegivingtest.Open(t, prizegivingtest.Options{})
	fixture.AddProgramDisplay(t, 0)
	startedAt := fixture.Clock.Now()
	service := newOverrideService(t, fixture)
	input := previewDegradedAlert(t, fixture, service, startedAt)
	if recovered, err := service.Recover(t.Context()); err != nil || recovered {
		t.Fatalf("recover a preview-only degradation = %t, %v", recovered, err)
	}
	if _, err := service.ActivateEmergencyAlert(t.Context(), fixture.Actor, input); !errors.Is(err, ErrRevision) {
		t.Fatalf("durable activation with a nondurable fingerprint = %v, want %v", err, ErrRevision)
	}
	service.markDegraded(nil)
	fixture.Clock.Set(startedAt.Add(time.Second))
	lost, err := service.ActivateEmergencyAlert(t.Context(), fixture.Actor, input)
	if err != nil {
		t.Fatalf("degraded retry of the refused activation: %v", err)
	}
	fixture.Clock.Set(startedAt.Add(2 * time.Second))
	for range 2 {
		if _, err = service.Recover(t.Context()); err != nil {
			t.Fatalf("recover: %v", err)
		}
		notices := service.RecoveryNotices(t.Context(), fixture.Actor, fixture.EventID)
		if len(notices) != 1 || notices[0].Kind != AlertNotRecorded ||
			notices[0].Override.ID != lost.ID || notices[0].Override.Text != lost.Text {
			t.Fatalf("recovery notices = %+v, want one AlertNotRecorded for %d", notices, lost.ID)
		}
	}
	otherProducer := fixture.Actor
	otherProducer.EventRoles = map[int]viewer.Role{fixture.EventID + 1: viewer.Producer}
	if notices := service.RecoveryNotices(t.Context(), otherProducer, fixture.EventID+1); len(notices) != 0 {
		t.Fatalf("recovery notices of another Event = %+v, want none", notices)
	}
	unauthorized := auth.Account{ID: fixture.Actor.ID, Name: fixture.Actor.Name}
	if notices := service.RecoveryNotices(t.Context(), unauthorized, fixture.EventID); len(notices) != 0 {
		t.Fatalf("recovery notices without Emergency Alert authority = %+v, want none", notices)
	}
	// This Operator holds Emergency Alert authority for one Lane only, so
	// the Event target of the alert is out of scope.
	laneOperator := auth.Account{
		ID: fixture.Actor.ID, Name: fixture.Actor.Name,
		EventRoles: map[int]viewer.Role{fixture.EventID: viewer.Operator},
		EventScopes: map[int]viewer.EventScope{fixture.EventID: {
			LaneIDs:      map[int]struct{}{1: {}},
			Capabilities: map[viewer.Capability]struct{}{viewer.EmergencyAlert: {}},
		}},
	}
	if notices := service.RecoveryNotices(t.Context(), laneOperator, fixture.EventID); len(notices) != 0 {
		t.Fatalf("recovery notices outside the target scope = %+v, want none", notices)
	}

	// A later recovery drains an alert that storage records. It has no
	// notice, and it replaces the notice of the earlier recovery.
	acceptDegradedAlert(t, fixture, service, fixture.Clock.Now())
	if recovered, recoverErr := service.Recover(t.Context()); recoverErr != nil || !recovered {
		t.Fatalf("later recover = %t, %v", recovered, recoverErr)
	}
	if notices := service.RecoveryNotices(t.Context(), fixture.Actor, fixture.EventID); len(notices) != 0 {
		t.Fatalf("recovery notices after a later recovery = %+v, want none", notices)
	}
}

// TestRecoveryNoticeNamesAClearThatWasNotRecorded accepts degraded
// Emergency Alert M, its clear, whose command ID a durable command already
// used, and then alert L on the same target. Recovery records M and L
// active, and records a command ID conflict for the clear of M, so the
// notice names the clear. A later durable clear of M does not remove the
// notice. It is not given to an actor without Emergency Alert authority.
func TestRecoveryNoticeNamesAClearThatWasNotRecorded(t *testing.T) {
	fixture := prizegivingtest.Open(t, prizegivingtest.Options{})
	fixture.AddProgramDisplay(t, 0)
	startedAt := fixture.Clock.Now()
	service := newOverrideService(t, fixture)
	usedCommandID := fixture.CommandID("used")
	if _, err := service.ActivateUrgentNotice(t.Context(), fixture.Actor, PriorityInput{
		EventID: fixture.EventID, Target: Target{Type: store.DisplayOverrideTargetEvent},
		Text: "Banner", Presentation: string(store.DisplayOverrideOverlay), DurationSeconds: 60,
		CommandID: usedCommandID,
	}); err != nil {
		t.Fatalf("activate the Urgent Notice: %v", err)
	}
	covered := acceptDegradedAlert(t, fixture, service, startedAt)
	fixture.Clock.Set(startedAt.Add(2 * time.Second))
	if _, err := service.Clear(t.Context(), fixture.Actor, ClearInput{
		EventID: fixture.EventID, OverrideID: covered.ID, ExpectedRevision: covered.Revision,
		Confirmed: true, ConfirmationMethod: "Keyboard", CommandID: usedCommandID,
	}); err != nil {
		t.Fatalf("clear degraded Emergency Alert: %v", err)
	}
	covering := acceptDegradedAlert(t, fixture, service, startedAt.Add(2*time.Second))
	if recovered, err := service.Recover(t.Context()); err != nil || !recovered {
		t.Fatalf("recover = %t, %v", recovered, err)
	}
	active, err := service.ListActive(t.Context(), fixture.Actor, fixture.EventID)
	if err != nil {
		t.Fatalf("list active Overrides: %v", err)
	}
	for _, id := range []int{covered.ID, covering.ID} {
		if !slices.ContainsFunc(active, func(item ActiveOverride) bool { return item.ID == id }) {
			t.Fatalf("active Overrides = %+v, want %d and %d", active, covered.ID, covering.ID)
		}
	}
	requireClearNotice := func(when string) {
		t.Helper()
		notices := service.RecoveryNotices(t.Context(), fixture.Actor, fixture.EventID)
		if len(notices) != 1 || notices[0].Kind != ClearNotRecorded || notices[0].Override.ID != covered.ID {
			t.Fatalf("recovery notices %s = %+v, want one ClearNotRecorded for %d", when, notices, covered.ID)
		}
	}
	requireClearNotice("after recovery")
	revision := active[slices.IndexFunc(active, func(item ActiveOverride) bool { return item.ID == covered.ID })].Revision
	if _, err = service.Clear(t.Context(), fixture.Actor, ClearInput{
		EventID: fixture.EventID, OverrideID: covered.ID, ExpectedRevision: revision,
		Confirmed: true, ConfirmationMethod: "Keyboard", CommandID: fixture.CommandID("durable-clear"),
	}); err != nil {
		t.Fatalf("clear the restored alert durably: %v", err)
	}
	requireClearNotice("after a durable clear of the alert")
	unauthorized := auth.Account{ID: fixture.Actor.ID, Name: fixture.Actor.Name}
	if notices := service.RecoveryNotices(t.Context(), unauthorized, fixture.EventID); len(notices) != 0 {
		t.Fatalf("recovery notices without Emergency Alert authority = %+v, want none", notices)
	}
}

// TestRecoveryNoticeUsesTheDurableTargetScope accepts a degraded Emergency
// Alert on a Program Channel that loses to a command ID conflict. Two
// Displays consume the channel, in Display Groups "a" and "b", and the
// cache holds only the Display in "a". The notice uses the scope that
// durable storage resolves after recovery, so it needs both groups, and
// the Emergency Alert capability. When the assignments change, it needs
// the new group. When the scope does not resolve, no notice is given.
func TestRecoveryNoticeUsesTheDurableTargetScope(t *testing.T) {
	fixture := prizegivingtest.Open(t, prizegivingtest.Options{})
	cachedDisplay := fixture.AddProgramDisplayAt(t, "Hall 0")
	uncachedDisplay := fixture.AddProgramDisplayAt(t, "Hall 0")
	setGroup := func(displayID int, groupKeys string) {
		fixture.Exec(t, `UPDATE display_assignments SET display_group_keys = ? WHERE display_id = ?`,
			groupKeys, displayID)
	}
	setGroup(cachedDisplay, `["a"]`)
	setGroup(uncachedDisplay, `["b"]`)
	startedAt := fixture.Clock.Now()
	service := newOverrideService(t, fixture)
	usedCommandID := fixture.CommandID("used")
	if _, err := service.ActivateUrgentNotice(t.Context(), fixture.Actor, PriorityInput{
		EventID: fixture.EventID, Target: Target{Type: store.DisplayOverrideTargetEvent},
		Text: "Banner", Presentation: string(store.DisplayOverrideOverlay), DurationSeconds: 60,
		CommandID: usedCommandID,
	}); err != nil {
		t.Fatalf("activate the Urgent Notice: %v", err)
	}
	if _, err := service.ProjectDisplaySnapshot("cached-display", store.DisplaySnapshotState{
		Display: store.Display{ID: cachedDisplay, Name: "Program"}, ActiveEventID: fixture.EventID,
		LocationID: fixture.LocationID(t, "Hall 0"), ViewKey: "competition-output",
		ProgramChannelID: fixture.Ceremonies[0].ID, DisplayGroupKeys: []string{"a"},
	}, nil, startedAt); err != nil {
		t.Fatalf("cache the Display: %v", err)
	}
	service.markDegraded(nil)
	input := PriorityInput{
		EventID: fixture.EventID, Target: programChannel(fixture),
		Text: "Evacuate", Confirmed: true, ConfirmationMethod: "Keyboard", CommandID: usedCommandID,
	}
	preview, err := service.PreviewEmergencyAlert(t.Context(), fixture.Actor, input)
	if err != nil {
		t.Fatalf("preview degraded Emergency Alert: %v", err)
	}
	input.PreviewFingerprint = preview.ConfirmationFingerprint
	input.Presentation = string(store.DisplayOverrideReplace)
	input.UntilCleared = true
	fixture.Clock.Set(startedAt.Add(time.Second))
	lost, err := service.ActivateEmergencyAlert(t.Context(), fixture.Actor, input)
	if err != nil {
		t.Fatalf("activate degraded Emergency Alert: %v", err)
	}
	if !service.canOperateDegradedEmergencyLocked(emergencyOperator(fixture, "a"), fixture.EventID, lost.Target) {
		t.Fatal("the cached scope does not admit the Operator of group a; the test needs it to")
	}
	if recovered, recoverErr := service.Recover(t.Context()); recoverErr != nil || !recovered {
		t.Fatalf("recover = %t, %v", recovered, recoverErr)
	}
	requireNotices := func(actor auth.Account, want int, when string) {
		t.Helper()
		notices := service.RecoveryNotices(t.Context(), actor, fixture.EventID)
		if len(notices) != want {
			t.Fatalf("recovery notices %s = %+v, want %d", when, notices, want)
		}
		if want != 0 && (notices[0].Kind != AlertNotRecorded || notices[0].Override.ID != lost.ID) {
			t.Fatalf("recovery notices %s = %+v, want AlertNotRecorded for %d", when, notices, lost.ID)
		}
	}
	requireNotices(fixture.Actor, 1, "for the Producer")
	requireNotices(emergencyOperator(fixture, "a"), 0, "for an Operator of the cached group only")
	requireNotices(emergencyOperator(fixture, "a", "b"), 1, "for an Operator of both groups")
	withoutCapability := emergencyOperator(fixture, "a", "b")
	withoutCapability.EventScopes[fixture.EventID] = viewer.EventScope{
		DisplayGroupKeys: withoutCapability.EventScopes[fixture.EventID].DisplayGroupKeys,
	}
	requireNotices(withoutCapability, 0, "for an Operator of both groups without Emergency Alert authority")

	setGroup(cachedDisplay, `["c"]`)
	setGroup(uncachedDisplay, `["c"]`)
	requireNotices(emergencyOperator(fixture, "a", "b"), 0, "for the earlier groups after a change")
	requireNotices(emergencyOperator(fixture, "c"), 1, "for the new group after a change")

	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if notices := service.RecoveryNotices(canceled, fixture.Actor, fixture.EventID); len(notices) != 0 {
		t.Fatalf("recovery notices when the scope does not resolve = %+v, want none", notices)
	}
}

// TestRecoveryGivesNoNoticeForAnAlertThatMemoryCleared recovers a queue in
// which an alert loses to a durable refusal and its clear then records a
// refusal. Displays did not show the alert at recovery, and the alert has
// no row, so recovery gives no notice.
func TestRecoveryGivesNoNoticeForAnAlertThatMemoryCleared(t *testing.T) {
	fixture := prizegivingtest.Open(t, prizegivingtest.Options{})
	fixture.AddProgramDisplay(t, 0)
	service := newOverrideService(t, fixture)
	queueAlertThatLosesToARefusal(t, fixture, service)
	if recovered, err := service.Recover(t.Context()); err != nil || !recovered {
		t.Fatalf("recover = %t, %v", recovered, err)
	}
	if notices := service.RecoveryNotices(t.Context(), fixture.Actor, fixture.EventID); len(notices) != 0 {
		t.Fatalf("recovery notices = %+v, want none", notices)
	}
}
