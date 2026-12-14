package store

import (
	"context"
	"errors"
	"strconv"
	"testing"
	"time"

	"github.com/dotwaffle/beamers/ent"
	"github.com/dotwaffle/beamers/ent/prizegiving"
	"github.com/dotwaffle/beamers/ent/session"
	"github.com/dotwaffle/beamers/ent/sessionpublishedversion"
	"github.com/dotwaffle/beamers/internal/prizegivingvalue"
	"github.com/dotwaffle/beamers/internal/viewer"
)

// revealPauseFixture is one Live Ceremony whose Program Output is a
// Revealing Result Item of 5 s, with two Displays that consume its Program
// Channel.
type revealPauseFixture struct {
	client       *ent.Client
	installation *SQLite
	event        *ent.Event
	ceremony     *ent.Session
	displayIDs   []int
	startedAt    time.Time
}

func newRevealPauseFixture(t *testing.T) revealPauseFixture {
	t.Helper()
	client := openEntTestClient(t)
	installation := &SQLite{client: client}
	ctx := hostMaintenanceContext(t.Context())
	event := createSchemaTestEvent(t, client)
	client.Installation.Create().SetActiveEventID(event.ID).SaveX(ctx)
	client.Rundown.Create().SetEventID(event.ID).SaveX(ctx)
	location := client.Location.Create().SetEventID(event.ID).SaveX(ctx)
	ceremony := client.Session.Create().
		SetEventID(event.ID).
		SetLifecycle(session.LifecycleLive).
		SetProgramOutputKind(session.ProgramOutputKindResult).
		SetProgramOutputResult(prizegivingvalue.ProgramOutput{
			ItemRef: prizegivingvalue.ItemRef{
				Kind:         prizegivingvalue.ItemEventAward,
				AwardKey:     "community",
				DisplayOrder: 1,
			},
		}).
		SaveX(ctx)
	client.SessionPublishedVersion.Create().
		SetSessionID(ceremony.ID).
		SetPublishedRevision(1).
		SetTitle("Prizegiving").
		SetType(sessionpublishedversion.TypeCeremony).
		SetAudienceVisibility(sessionpublishedversion.AudienceVisibilityPublic).
		SetPlannedStart(time.Date(2026, 8, 21, 14, 0, 0, 0, time.UTC)).
		SetPlannedEnd(time.Date(2026, 8, 21, 15, 0, 0, 0, time.UTC)).
		SetTimingPolicy(sessionpublishedversion.TimingPolicyFixedEnd).
		SetMinimumDurationSeconds(1800).
		SetStartBoundary(sessionpublishedversion.StartBoundaryHard).
		SetEndBoundary(sessionpublishedversion.EndBoundaryHard).
		AddLocationIDs(location.ID).
		SaveX(ctx)
	client.SessionRun.Create().
		SetSessionID(ceremony.ID).
		SetActualStart(time.Date(2026, 8, 21, 14, 0, 0, 0, time.UTC)).
		SetSnapshotJSON(`{"type":"Ceremony","location_ids":[` +
			strconv.Itoa(location.ID) + `]}`).
		SaveX(ctx)
	startedAt := time.Date(2026, 8, 21, 14, 1, 0, 0, time.UTC)
	ref := prizegivingvalue.ItemRef{
		Kind: prizegivingvalue.ItemEventAward, AwardKey: "community",
		DisplayOrder: 1,
	}
	client.Prizegiving.Create().
		SetEventID(event.ID).
		SetCeremonySessionID(ceremony.ID).
		SetLocked(true).
		SetItemStates([]prizegivingvalue.StageState{{
			ItemRef: ref, Status: prizegivingvalue.StageRevealing,
			Release:         prizegivingvalue.ReleaseHeld,
			RevealStartedAt: startedAt, RevealDurationNanos: int64(5 * time.Second),
		}}).
		SetCreatedByAccountID(1).
		SaveX(ctx)
	displayIDs := make([]int, 0, 2)
	for index, groups := range [][]string{{"left"}, {"right"}} {
		display := client.Display.Create().
			SetName("Program " + strconv.Itoa(index+1)).
			SetEnrolledAt(startedAt).
			SaveX(ctx)
		displayIDs = append(displayIDs, display.ID)
		client.DisplayAssignment.Create().
			SetDisplayID(display.ID).
			SetEventID(event.ID).
			SetLocationID(location.ID).
			SetViewKey("competition-output").
			SetDisplayGroupKeys(groups).
			SaveX(ctx)
	}
	return revealPauseFixture{
		client: client, installation: installation, event: event, ceremony: ceremony,
		displayIDs: displayIDs, startedAt: startedAt,
	}
}

// hostContext returns a context that names host maintenance.
func (revealPauseFixture) hostContext(t *testing.T) context.Context {
	t.Helper()
	return hostMaintenanceContext(t.Context())
}

// producerContext returns a context of a Producer of the Event.
func (fixture revealPauseFixture) producerContext(t *testing.T) context.Context {
	t.Helper()
	return viewer.NewContext(hostMaintenanceContext(t.Context()), viewer.Identity{
		AccountID:  1,
		EventRoles: map[int]viewer.Role{fixture.event.ID: viewer.Producer},
	})
}

func TestReplaceOverridePausesOnlyFullProgramChannelCoverage(t *testing.T) {
	t.Parallel()
	fixture := newRevealPauseFixture(t)
	client, installation, event, ceremony := fixture.client, fixture.installation, fixture.event, fixture.ceremony
	ctx, producerContext, startedAt, displayIDs := fixture.hostContext(t), fixture.producerContext(t), fixture.startedAt, fixture.displayIDs

	activatePriorityOverride(t, installation, producerContext, ActivatePriorityOverrideParams{
		EventID: event.ID,
		Target: DisplayOverrideTarget{
			Type: DisplayOverrideTargetProgramChannel,
			ID:   ceremony.ID,
		},
		Kind: DisplayOverrideUrgentNotice, Presentation: DisplayOverrideOverlay,
		Text: "Overlay", UntilCleared: true, Now: startedAt.Add(time.Second),
		WriterAt: startedAt.Add(time.Second),
	})
	assertRevealPause(t, client, ceremony.ID, time.Time{}, 0)

	activatePriorityOverride(t, installation, producerContext, ActivatePriorityOverrideParams{
		EventID: event.ID,
		Target: DisplayOverrideTarget{
			Type: DisplayOverrideTargetDisplay,
			ID:   displayIDs[0],
		},
		Kind: DisplayOverrideUrgentNotice, Presentation: DisplayOverrideReplace,
		Text: "Partial", UntilCleared: true, Now: startedAt.Add(2 * time.Second),
		WriterAt: startedAt.Add(2 * time.Second),
	})
	assertRevealPause(t, client, ceremony.ID, time.Time{}, 0)

	full := activatePriorityOverride(
		t,
		installation,
		producerContext,
		ActivatePriorityOverrideParams{
			EventID: event.ID,
			Target: DisplayOverrideTarget{
				Type: DisplayOverrideTargetProgramChannel,
				ID:   ceremony.ID,
			},
			Kind: DisplayOverrideUrgentNotice, Presentation: DisplayOverrideReplace,
			Text: "Full", UntilCleared: true, Now: startedAt.Add(3 * time.Second),
			WriterAt: startedAt.Add(3 * time.Second),
		},
	)
	assertRevealPause(t, client, ceremony.ID, startedAt.Add(3*time.Second), 0)

	clearCommand := beginCommand(t, installation, producerContext)
	if _, err := clearCommand.Displays().ClearDisplayOverride(
		producerContext,
		event.ID,
		full.ID,
		full.Revision,
		startedAt.Add(13*time.Second),
		startedAt.Add(13*time.Second),
		false,
	); err != nil {
		t.Fatalf("clear full Replace Override: %v", err)
	}
	if err := clearCommand.Commit(); err != nil {
		t.Fatalf("commit full Replace clear: %v", err)
	}
	assertRevealPause(t, client, ceremony.ID, time.Time{}, 10*time.Second)
	state := client.Prizegiving.Query().OnlyX(ctx).ItemStates[0]
	if early := state.EffectiveAt(startedAt.Add(14 * time.Second)); early.Status !=
		prizegivingvalue.StageRevealing {
		t.Fatalf("early resumed Reveal = %+v", early)
	}
	if complete := state.EffectiveAt(startedAt.Add(15 * time.Second)); complete.Status !=
		prizegivingvalue.StageRevealed {
		t.Fatalf("completed resumed Reveal = %+v", complete)
	}
	activatePriorityOverride(t, installation, producerContext, ActivatePriorityOverrideParams{
		EventID: event.ID,
		Target: DisplayOverrideTarget{
			Type: DisplayOverrideTargetProgramChannel,
			ID:   ceremony.ID,
		},
		Kind: DisplayOverrideUrgentNotice, Presentation: DisplayOverrideReplace,
		Text: "After completion", UntilCleared: true, Now: startedAt.Add(20 * time.Second),
		WriterAt: startedAt.Add(20 * time.Second),
	})
	assertRevealPause(t, client, ceremony.ID, time.Time{}, 10*time.Second)
	storedSession := client.Session.GetX(ctx, ceremony.ID)
	storedRun := storedSession.QueryRuns().OnlyX(ctx)
	if storedSession.ProgramOutputRevision != 2 ||
		storedSession.Lifecycle != session.LifecycleLive ||
		storedRun.ActualStart != time.Date(2026, 8, 21, 14, 0, 0, 0, time.UTC) ||
		!storedRun.ActualEnd.IsZero() {
		t.Fatalf(
			"Reveal Override changed Session timing: session=%+v run=%+v",
			storedSession,
			storedRun,
		)
	}
}

func activatePriorityOverride(
	t *testing.T,
	installation *SQLite,
	ctx context.Context,
	params ActivatePriorityOverrideParams,
) DisplayOverride {
	t.Helper()
	transaction := beginCommand(t, installation, ctx)
	activated, err := transaction.Displays().ActivatePriorityOverride(ctx, params)
	if err != nil {
		t.Fatalf("activate %s Override: %v", params.Presentation, err)
	}
	if err = transaction.Commit(); err != nil {
		t.Fatalf("commit %s Override: %v", params.Presentation, err)
	}
	return activated
}

func assertRevealPause(
	t *testing.T,
	client *ent.Client,
	ceremonyID int,
	pausedAt time.Time,
	pausedDuration time.Duration,
) {
	t.Helper()
	state := client.Prizegiving.Query().
		Where(prizegiving.CeremonySessionIDEQ(ceremonyID)).
		OnlyX(hostMaintenanceContext(t.Context())).
		ItemStates[0]
	if state.RevealPausedAt != pausedAt ||
		time.Duration(state.RevealPausedNanos) != pausedDuration {
		t.Fatalf("Reveal pause state = %+v", state)
	}
}

// revisions returns the Prizegiving operation revision and the Program
// Output revision of the Ceremony.
func (fixture revealPauseFixture) revisions(t *testing.T) (int, int) {
	t.Helper()
	plan := fixture.client.Prizegiving.Query().
		Where(prizegiving.CeremonySessionIDEQ(fixture.ceremony.ID)).
		OnlyX(fixture.hostContext(t))
	return plan.OperationRevision, fixture.client.Session.GetX(fixture.hostContext(t), fixture.ceremony.ID).ProgramOutputRevision
}

func (fixture revealPauseFixture) activateTechnicalDifficulties(t *testing.T, groupKey string, at time.Time) {
	t.Helper()
	transaction := beginCommand(t, fixture.installation, fixture.producerContext(t))
	if _, err := transaction.Displays().ActivateTechnicalDifficulties(
		fixture.producerContext(t), ActivateTechnicalDifficultiesParams{
			EventID: fixture.event.ID, TargetGroupKey: groupKey,
			UntilCleared: true, Now: at, WriterAt: at,
		},
	); err != nil {
		t.Fatalf("activate Technical Difficulties: %v", err)
	}
	if err := transaction.Commit(); err != nil {
		t.Fatalf("commit Technical Difficulties: %v", err)
	}
}

// TestEmergencyRevealReconcileFailureKeepsTheAlert injects a failure after
// each write of the reconcile of an Emergency Alert. The alert commits,
// both revisions stay equal, and the next write stores the pause. The same
// failure fails an Urgent Notice.
func TestEmergencyRevealReconcileFailureKeepsTheAlert(t *testing.T) {
	for _, write := range []string{"plan", "session"} {
		t.Run(write, func(t *testing.T) {
			fixture := newRevealPauseFixture(t)
			failed := errors.New("injected Reveal pause failure")
			faults := 0
			revealPauseFault = func(sessionID int, got string) error {
				if sessionID == fixture.ceremony.ID && got == write {
					faults++
					return failed
				}
				return nil
			}
			t.Cleanup(func() { revealPauseFault = nil })
			planBefore, sessionBefore := fixture.revisions(t)
			alertAt := fixture.startedAt.Add(time.Second)
			params := ActivatePriorityOverrideParams{
				EventID: fixture.event.ID, Target: DisplayOverrideTarget{Type: DisplayOverrideTargetEvent},
				Kind: DisplayOverrideEmergencyAlert, Presentation: DisplayOverrideReplace,
				Text: "Evacuate", UntilCleared: true, Now: alertAt, WriterAt: alertAt,
			}
			preview, err := fixture.installation.Displays().PreviewPriorityOverride(fixture.producerContext(t), params)
			if err != nil {
				t.Fatalf("preview Emergency Alert: %v", err)
			}
			params.ConfirmationFingerprint = mustPreviewFingerprint(t, preview)

			urgent := params
			urgent.Kind, urgent.ConfirmationFingerprint = DisplayOverrideUrgentNotice, ""
			urgentTx := beginCommand(t, fixture.installation, fixture.producerContext(t))
			if _, err = urgentTx.Displays().ActivatePriorityOverride(
				fixture.producerContext(t), urgent,
			); !errors.Is(err, failed) {
				t.Fatalf("Urgent Notice with a failed reconcile = %v, want %v", err, failed)
			}
			_ = urgentTx.Rollback()

			faults = 0
			activateTx := beginCommand(t, fixture.installation, fixture.producerContext(t))
			if _, err = activateTx.Displays().ActivatePriorityOverride(fixture.producerContext(t), params); err != nil {
				t.Fatalf("Emergency Alert with a failed reconcile: %v", err)
			}
			if faults != 1 {
				t.Fatalf("Emergency reconcile faults = %d, want 1", faults)
			}
			if err = activateTx.Commit(); err != nil {
				t.Fatalf("commit Emergency Alert: %v", err)
			}
			if count := fixture.client.DisplayOverride.Query().CountX(fixture.hostContext(t)); count != 1 {
				t.Fatalf("Display Overrides = %d, want the Emergency Alert", count)
			}
			planAfter, sessionAfter := fixture.revisions(t)
			if planAfter != planBefore || sessionAfter != sessionBefore || planAfter != sessionAfter {
				t.Fatalf("revisions = plan %d, session %d; want both %d", planAfter, sessionAfter, planBefore)
			}
			assertRevealPause(t, fixture.client, fixture.ceremony.ID, time.Time{}, 0)

			revealPauseFault = nil
			nextAt := fixture.startedAt.Add(2 * time.Second)
			fixture.activateTechnicalDifficulties(t, "left", nextAt)
			assertRevealPause(t, fixture.client, fixture.ceremony.ID, nextAt, 0)
			if planNext, sessionNext := fixture.revisions(t); planNext != sessionNext {
				t.Fatalf("revisions after the next write = plan %d, session %d", planNext, sessionNext)
			}
		})
	}
}

func (fixture revealPauseFixture) degradedAlert(t *testing.T, createdAt time.Time) DisplayOverride {
	t.Helper()
	account := fixture.client.Account.Create().
		SetName("Ada Admin").
		SetNormalizedName("ada admin").
		SetAdministrator(true).
		SaveX(fixture.hostContext(t))
	return DisplayOverride{
		ID: 1_000_000_001, EventID: fixture.event.ID,
		TargetGroupKey: "event", Target: DisplayOverrideTarget{Type: DisplayOverrideTargetEvent},
		Kind: DisplayOverrideEmergencyAlert, Presentation: DisplayOverrideReplace,
		Text: "Evacuate", Emphasis: StageMessageNormal, UntilCleared: true,
		Revision: 1, CreatedByAccountID: account.ID, CreatedAt: createdAt, Nondurable: true,
	}
}

func (fixture revealPauseFixture) persistDegraded(t *testing.T, params PersistDegradedEmergencyAlertParams) {
	t.Helper()
	transaction := beginCommand(t, fixture.installation, fixture.hostContext(t))
	if _, err := transaction.Displays().PersistDegradedEmergencyAlert(fixture.hostContext(t), params); err != nil {
		t.Fatalf("persist degraded Emergency Alert: %v", err)
	}
	if err := transaction.Commit(); err != nil {
		t.Fatalf("commit degraded Emergency Alert: %v", err)
	}
}

// TestDegradedEmergencyAlertPausesFromItsPersistTime persists an alert
// that the process accepted at T+1 s. It pauses the Reveal only from its
// persist time at T+3 s.
func TestDegradedEmergencyAlertPausesFromItsPersistTime(t *testing.T) {
	t.Parallel()
	fixture := newRevealPauseFixture(t)
	alert := fixture.degradedAlert(t, fixture.startedAt.Add(time.Second))
	persistedAt := fixture.startedAt.Add(3 * time.Second)
	fixture.persistDegraded(t, PersistDegradedEmergencyAlertParams{Outcome: alert, WriterAt: persistedAt})
	assertRevealPause(t, fixture.client, fixture.ceremony.ID, persistedAt, 0)
}

// TestDegradedEmergencyActivationWithItsClearAddsNoCoverage persists an
// activation whose clear the degraded state already holds. An unrelated
// write then reconciles. The activation adds no coverage. The row is
// already cleared, so the store refuses a second persist of the clear.
func TestDegradedEmergencyActivationWithItsClearAddsNoCoverage(t *testing.T) {
	t.Parallel()
	fixture := newRevealPauseFixture(t)
	alert := fixture.degradedAlert(t, fixture.startedAt.Add(time.Second))
	cleared := alert
	cleared.Revision, cleared.ClearedAt = 2, fixture.startedAt.Add(2*time.Second)
	fixture.persistDegraded(t, PersistDegradedEmergencyAlertParams{
		Outcome: alert, Clear: cleared, WriterAt: fixture.startedAt.Add(3 * time.Second),
	})
	assertRevealPause(t, fixture.client, fixture.ceremony.ID, time.Time{}, 0)
	fixture.activateTechnicalDifficulties(t, "left", fixture.startedAt.Add(4*time.Second))
	assertRevealPause(t, fixture.client, fixture.ceremony.ID, time.Time{}, 0)
	repeatTx := beginCommand(t, fixture.installation, fixture.hostContext(t))
	if _, err := repeatTx.Displays().PersistDegradedEmergencyAlert(
		fixture.hostContext(t), PersistDegradedEmergencyAlertParams{
			Outcome: cleared, WriterAt: fixture.startedAt.Add(5 * time.Second),
		},
	); !errors.Is(err, ErrDisplayOverrideRevision) {
		t.Fatalf("repeat of the persisted clear = %v, want %v", err, ErrDisplayOverrideRevision)
	}
	_ = repeatTx.Rollback()
	stored := fixture.client.DisplayOverride.GetX(fixture.hostContext(t), alert.ID)
	if stored.Revision != 2 || stored.ClearedAt == nil || !stored.ClearedAt.Equal(cleared.ClearedAt) {
		t.Fatalf("persisted degraded Emergency Alert = %+v", stored)
	}
}
