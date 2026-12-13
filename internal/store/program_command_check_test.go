package store

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/dotwaffle/beamers/ent"
	"github.com/dotwaffle/beamers/ent/competitionentry"
	"github.com/dotwaffle/beamers/ent/session"
	"github.com/dotwaffle/beamers/ent/sessionpublishedversion"
	"github.com/dotwaffle/beamers/internal/prizegivingvalue"
	"github.com/dotwaffle/beamers/internal/systemactor"
	"github.com/dotwaffle/beamers/internal/viewer"
)

// checkInCommittedCommand runs one guard check in a command transaction and
// commits it, as a refused command commits its receipt. A write of the check
// would persist.
func checkInCommittedCommand(
	t *testing.T,
	installation *SQLite,
	ctx context.Context,
	check func(*CommandTx) error,
) error {
	t.Helper()
	command := beginCommand(t, installation, ctx)
	err := check(command)
	if commitErr := command.Commit(); commitErr != nil {
		t.Fatalf("commit check: %v", commitErr)
	}
	return err
}

// TestProgramCommandChecksRefuseBeforeAnyWrite pins that each guard of the
// Program command writes is a read-only check, so a service can commit a
// refusal of the check in a Command Receipt without partial work.
func TestProgramCommandChecksRefuseBeforeAnyWrite(t *testing.T) {
	t.Parallel()
	client := openEntTestClient(t)
	installation := &SQLite{client: client}
	fixtureContext := hostMaintenanceContext(t.Context())
	event := createSchemaTestEvent(t, client)
	competition := client.Session.Create().
		SetEventID(event.ID).
		SetEntryOrderSeed(11).
		SaveX(fixtureContext)
	now := time.Date(2026, 8, 21, 12, 0, 0, 0, time.UTC)
	client.SessionPublishedVersion.Create().
		SetSessionID(competition.ID).
		SetPublishedRevision(1).
		SetTitle("Checked Competition").
		SetType(sessionpublishedversion.TypeCompetition).
		SetAudienceVisibility(sessionpublishedversion.AudienceVisibilityPublic).
		SetPlannedStart(now).
		SetPlannedEnd(now.Add(time.Hour)).
		SetTimingPolicy(sessionpublishedversion.TimingPolicyFixedEnd).
		SetMinimumDurationSeconds(1800).
		SetStartBoundary(sessionpublishedversion.StartBoundaryHard).
		SetEndBoundary(sessionpublishedversion.EndBoundaryHard).
		SetSubmissionDeadline(now.Add(2 * time.Hour)).
		SaveX(fixtureContext)
	entry := client.CompetitionEntry.Create().
		SetEventID(event.ID).
		SetCompetitionSessionID(competition.ID).
		SetName("Checked Entry").
		SetDisposition(competitionentry.DispositionIncluded).
		SaveX(fixtureContext)
	ctx := viewer.NewContext(hostMaintenanceContext(t.Context()), viewer.Identity{
		AccountID: 1, EventRoles: map[int]viewer.Role{event.ID: viewer.Producer},
	})
	_, fingerprint, err := installation.LoadCompetitionEntryOrder(ctx, event.ID, competition.ID)
	if err != nil {
		t.Fatalf("load Entry Order: %v", err)
	}
	take := TakeProgramItemParams{
		EventID: event.ID, SessionID: competition.ID, ExpectedRevision: 0,
		Item:                  ProgramItem{Kind: ProgramItemEntry, EntryID: entry.ID},
		EntryOrderFingerprint: fingerprint, Now: now,
	}
	checkTake := func(params TakeProgramItemParams) error {
		return checkInCommittedCommand(t, installation, ctx, func(command *CommandTx) error {
			return command.Program().CheckTakeProgramItem(ctx, params)
		})
	}
	checkResult := func() error {
		return checkInCommittedCommand(t, installation, ctx, func(command *CommandTx) error {
			return command.CheckPrizegivingResultAction(ctx, event.ID, competition.ID)
		})
	}

	if err = checkTake(take); !errors.Is(err, ErrEventNotActive) {
		t.Fatalf("Take check of a non-Active Event = %v, want %v", err, ErrEventNotActive)
	}
	if err = checkResult(); !errors.Is(err, ErrEventNotActive) {
		t.Fatalf("Result action check of a non-Active Event = %v, want %v", err, ErrEventNotActive)
	}
	client.Installation.Create().SetActiveEventID(event.ID).SaveX(fixtureContext)
	if err = checkTake(take); !errors.Is(err, ErrEntryOrderLocked) {
		t.Fatalf("Entry Take check before the Competition is Live = %v, want %v", err, ErrEntryOrderLocked)
	}
	stale := take
	stale.ExpectedRevision = 4
	if err = checkTake(stale); !errors.Is(err, ErrProgramRevision) {
		t.Fatalf("stale Take check = %v, want %v", err, ErrProgramRevision)
	}
	unknown := take
	unknown.Item = ProgramItem{Kind: ProgramItemEntry, EntryID: entry.ID + 100}
	if err = checkTake(unknown); !errors.Is(err, ErrProgramItem) {
		t.Fatalf("unknown item Take check = %v, want %v", err, ErrProgramItem)
	}

	competition.Update().SetLifecycle(session.LifecycleLive).SaveX(fixtureContext)
	client.SessionRun.Create().
		SetSessionID(competition.ID).
		SetActualStart(now).
		SetSnapshotJSON(`{"type":"Competition"}`).
		SaveX(fixtureContext)
	staleOrder := take
	staleOrder.EntryOrderFingerprint = "stale"
	if err = checkTake(staleOrder); !errors.Is(err, ErrEntryOrderPreviewStale) {
		t.Fatalf("stale Entry Order Take check = %v, want %v", err, ErrEntryOrderPreviewStale)
	}
	staleOrder = take
	staleOrder.ExpectedEntryOrderRevision = 3
	if err = checkTake(staleOrder); !errors.Is(err, ErrEntryOrderRevision) {
		t.Fatalf("stale Entry Order revision Take check = %v, want %v", err, ErrEntryOrderRevision)
	}

	deferEntry := DeferCompetitionEntryParams{
		EventID: event.ID, SessionID: competition.ID, EntryID: entry.ID,
		ExpectedEntryRevision: entry.Revision, Now: now,
	}
	checkDefer := func(params DeferCompetitionEntryParams) error {
		return checkInCommittedCommand(t, installation, ctx, func(command *CommandTx) error {
			return command.Program().CheckDeferCompetitionEntry(ctx, params)
		})
	}
	staleDefer := deferEntry
	staleDefer.ExpectedProgramRevision = 2
	if err = checkDefer(staleDefer); !errors.Is(err, ErrProgramRevision) {
		t.Fatalf("stale Defer check = %v, want %v", err, ErrProgramRevision)
	}
	staleDefer = deferEntry
	staleDefer.ExpectedEntryRevision = entry.Revision + 1
	if err = checkDefer(staleDefer); !errors.Is(err, ErrCompetitionEntryRevision) {
		t.Fatalf("stale Entry Defer check = %v, want %v", err, ErrCompetitionEntryRevision)
	}
	missingEntry := deferEntry
	missingEntry.EntryID = entry.ID + 100
	if err = checkDefer(missingEntry); !errors.Is(err, ErrCompetitionEntryNotFound) {
		t.Fatalf("Defer check of a missing Entry = %v, want %v", err, ErrCompetitionEntryNotFound)
	}
	// The Entry is not the canonical Next item before Starting is taken.
	if err = checkDefer(deferEntry); !errors.Is(err, ErrCompetitionEntryDefer) {
		t.Fatalf("Defer check of a non-Next Entry = %v, want %v", err, ErrCompetitionEntryDefer)
	}

	// A passed check writes nothing: the Take that follows it still sees
	// revision 0 and an unpresented Entry.
	if err = checkTake(take); err != nil {
		t.Fatalf("Take check = %v", err)
	}
	if found := client.CompetitionEntry.GetX(fixtureContext, entry.ID); !found.FirstPresentedAt.IsZero() {
		t.Fatal("Take check presented the Entry")
	}
	for revision, kind := range []ProgramItemKind{ProgramItemUpcoming, ProgramItemStarting} {
		takeProgramItem(t, installation, ctx, TakeProgramItemParams{
			EventID: event.ID, SessionID: competition.ID, ExpectedRevision: revision,
			Item: ProgramItem{Kind: kind}, Now: now,
		})
	}
	deferEntry.ExpectedProgramRevision = 2
	if err = checkDefer(deferEntry); err != nil {
		t.Fatalf("Defer check of the Next Entry = %v", err)
	}
	if found := client.CompetitionEntry.GetX(fixtureContext, entry.ID); found.Revision != entry.Revision ||
		found.PresentationStatus != competitionentry.PresentationStatusScheduled {
		t.Fatalf("Defer check changed the Entry to %+v", found)
	}
	take.ExpectedRevision = 2
	taken := takeProgramItem(t, installation, ctx, take)
	if taken.Revision != 3 || taken.Output.EntryID != entry.ID {
		t.Fatalf("Take after its check = %+v", taken)
	}
}

func TestTakeCheckRefusesAResultBeforeItsCeremonyIsLive(t *testing.T) {
	t.Parallel()
	client := openEntTestClient(t)
	installation := &SQLite{client: client}
	fixtureContext := hostMaintenanceContext(t.Context())
	event := createSchemaTestEvent(t, client)
	client.Installation.Create().SetActiveEventID(event.ID).SaveX(fixtureContext)
	ceremony := createPublishedResultsSession(
		t, client, event.ID, sessionpublishedversion.TypeCeremony, "Prizegiving",
	)
	ceremony.Update().SetLifecycle(session.LifecycleScheduled).SaveX(fixtureContext)
	ctx := producerTestContext(t, event.ID)
	channel := lockTestPrizegiving(t, installation, client, event.ID, ceremony.ID)
	take := TakeProgramItemParams{
		EventID: event.ID, SessionID: ceremony.ID, ExpectedRevision: 0,
		Item: channel.Next, Now: time.Date(2026, 8, 21, 14, 0, 0, 0, time.UTC),
		ResultState: &PrizegivingStageState{
			Ref: channel.Next.Result.Ref, Status: "Taken", Release: "Held",
		},
	}
	err := checkInCommittedCommand(t, installation, ctx, func(command *CommandTx) error {
		return command.Program().CheckTakeProgramItem(ctx, take)
	})
	if !errors.Is(err, ErrPrizegivingNotLive) {
		t.Fatalf("Result Take check before the Ceremony is Live = %v, want %v", err, ErrPrizegivingNotLive)
	}
}

// TestResultActionCheckRequiresALiveCeremony pins the lifecycle rule of every
// Prizegiving Result action: a delayed action that arrives before the
// Ceremony starts or after it ends is refused before any write.
func TestResultActionCheckRequiresALiveCeremony(t *testing.T) {
	t.Parallel()
	client := openEntTestClient(t)
	installation := &SQLite{client: client}
	fixtureContext := hostMaintenanceContext(t.Context())
	event := createSchemaTestEvent(t, client)
	client.Installation.Create().SetActiveEventID(event.ID).SaveX(fixtureContext)
	ceremony := createPublishedResultsSession(
		t, client, event.ID, sessionpublishedversion.TypeCeremony, "Prizegiving",
	)
	other := createSchemaTestEvent(t, client)
	otherCeremony := createPublishedResultsSession(
		t, client, other.ID, sessionpublishedversion.TypeCeremony, "Other Prizegiving",
	)
	ctx := producerTestContext(t, event.ID)
	check := func(sessionID int) error {
		return checkInCommittedCommand(t, installation, ctx, func(command *CommandTx) error {
			return command.CheckPrizegivingResultAction(ctx, event.ID, sessionID)
		})
	}

	for _, lifecycle := range []session.Lifecycle{
		session.LifecycleScheduled, session.LifecycleEnded, session.LifecycleCanceled,
	} {
		ceremony.Update().SetLifecycle(lifecycle).SaveX(fixtureContext)
		if err := check(ceremony.ID); !errors.Is(err, ErrPrizegivingNotLive) {
			t.Errorf("Result action check of a %s Ceremony = %v, want %v", lifecycle, err, ErrPrizegivingNotLive)
		}
	}
	ceremony.Update().SetLifecycle(session.LifecycleLive).SaveX(fixtureContext)
	if err := check(ceremony.ID); err != nil {
		t.Errorf("Result action check of a Live Ceremony = %v", err)
	}
	otherCeremony.Update().SetLifecycle(session.LifecycleLive).SaveX(fixtureContext)
	if err := check(otherCeremony.ID); !errors.Is(err, ErrSessionNotFound) {
		t.Errorf("Result action check of a Ceremony of another Event = %v, want %v", err, ErrSessionNotFound)
	}
}

// producerTestContext is the context of a Producer of the Event.
func producerTestContext(t *testing.T, eventID int) context.Context {
	t.Helper()
	return viewer.NewContext(hostMaintenanceContext(t.Context()), viewer.Identity{
		AccountID: 1, EventRoles: map[int]viewer.Role{eventID: viewer.Producer},
	})
}

// lockTestPrizegiving locks a one-Result Prizegiving for the Ceremony and
// returns its Program Channel.
func lockTestPrizegiving(
	t *testing.T,
	installation *SQLite,
	client *ent.Client,
	eventID, ceremonyID int,
) ProgramChannelState {
	t.Helper()
	ctx := producerTestContext(t, eventID)
	competition := createPublishedResultsSession(
		t, client, eventID, sessionpublishedversion.TypeCompetition, "Final",
	)
	command := beginCommand(t, installation, ctx)
	draft, err := command.SaveCompetitionResultsDraft(ctx, SaveCompetitionResultsDraftParams{
		EventID: eventID, SessionID: competition.ID,
		Disposition: "Publish", ScoreType: "None",
		ScoreVisibility: "Public", ScoreRequirement: "Optional",
		ScoreInterpretation: "Informational", CreatedByAccountID: 1,
		Now: time.Date(2026, 8, 21, 13, 0, 0, 0, time.UTC),
	})
	if err != nil {
		t.Fatalf("save Results Draft: %v", err)
	}
	if err = command.Commit(); err != nil {
		t.Fatalf("commit Results Draft: %v", err)
	}
	client.Prizegiving.Create().
		SetEventID(eventID).
		SetCeremonySessionID(ceremonyID).
		SetRevision(1).
		SetLocked(true).
		SetPreflightLock(prizegivingvalue.Lock{
			PlanRevision: 1,
			CompetitionSources: []prizegivingvalue.CompetitionLock{{
				SessionID: competition.ID, DraftID: draft.ID,
				DraftRevision: draft.Revision, Disposition: draft.Disposition,
			}},
			Sequence: []prizegivingvalue.LockedItem{{
				Item: prizegivingvalue.Item{
					ItemRef: prizegivingvalue.ItemRef{
						Kind: "CompetitionResults", CompetitionSessionID: competition.ID,
						DisplayOrder: 1,
					},
					RevealMethod: "SequentialPodium",
				},
				RevealSeed: 73,
			}},
		}).
		SetCreatedByAccountID(1).
		SaveX(hostMaintenanceContext(t.Context()))
	channel, err := installation.Program().LoadProgramChannel(ctx, eventID, ceremonyID)
	if err != nil || channel.Next.Result == nil {
		t.Fatalf("load Prizegiving Program Channel = %+v, %v", channel, err)
	}
	return channel
}

// TestProgramCommandChecksRefuseAnUndeclaredActor pins the actor gate of each
// check: a Display is not an actor that the checks declare.
func TestProgramCommandChecksRefuseAnUndeclaredActor(t *testing.T) {
	t.Parallel()
	installation := &SQLite{client: openEntTestClient(t)}
	command := beginCommand(t, installation, hostMaintenanceContext(t.Context()))
	// The rollback runs in the test body: the test context is canceled
	// before cleanups run, and database/sql then rolls the transaction
	// back by itself.
	defer func() {
		if err := command.Rollback(); err != nil {
			t.Errorf("roll back check transaction: %v", err)
		}
	}()
	ctx := systemactor.NewContext(t.Context(), systemactor.Display)
	checks := map[string]error{
		"CheckTakeProgramItem":         command.Program().CheckTakeProgramItem(ctx, TakeProgramItemParams{}),
		"CheckDeferCompetitionEntry":   command.Program().CheckDeferCompetitionEntry(ctx, DeferCompetitionEntryParams{}),
		"CheckPrizegivingResultAction": command.CheckPrizegivingResultAction(ctx, 0, 0),
	}
	for name, err := range checks {
		if !errors.Is(err, ErrActorNotPermitted) {
			t.Errorf("%s by a Display = %v, want %v", name, err, ErrActorNotPermitted)
		}
	}
}
