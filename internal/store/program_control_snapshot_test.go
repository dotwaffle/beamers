package store

import (
	"errors"
	"testing"
	"time"

	"github.com/dotwaffle/beamers/ent/competitionentry"
	"github.com/dotwaffle/beamers/ent/session"
	"github.com/dotwaffle/beamers/ent/sessionpublishedversion"
	"github.com/dotwaffle/beamers/internal/systemactor"
	"github.com/dotwaffle/beamers/internal/viewer"
)

// TestProgramControlSnapshotGivesTheGuardsThatATakeAccepts pins that the
// snapshot carries the titles, the Entry revisions and the Entry Order
// fingerprint of the same Entry rows, and that a Take and a Defer accept
// those values until an Entry changes.
func TestProgramControlSnapshotGivesTheGuardsThatATakeAccepts(t *testing.T) {
	t.Parallel()
	client := openEntTestClient(t)
	installation := &SQLite{client: client}
	fixtureContext := hostMaintenanceContext(t.Context())
	event := createSchemaTestEvent(t, client)
	competition := client.Session.Create().
		SetEventID(event.ID).
		SetEntryOrderSeed(7).
		SetLifecycle(session.LifecycleLive).
		SaveX(fixtureContext)
	now := time.Date(2026, 8, 21, 12, 0, 0, 0, time.UTC)
	client.SessionPublishedVersion.Create().
		SetSessionID(competition.ID).
		SetPublishedRevision(1).
		SetTitle("Snapshot Competition").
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
	client.SessionRun.Create().
		SetSessionID(competition.ID).
		SetActualStart(now).
		SetSnapshotJSON(`{"type":"Competition"}`).
		SaveX(fixtureContext)
	client.Installation.Create().SetActiveEventID(event.ID).SaveX(fixtureContext)
	first := client.CompetitionEntry.Create().
		SetEventID(event.ID).SetCompetitionSessionID(competition.ID).
		SetName("First Entry").SetDisposition(competitionentry.DispositionIncluded).
		SaveX(fixtureContext)
	second := client.CompetitionEntry.Create().
		SetEventID(event.ID).SetCompetitionSessionID(competition.ID).
		SetName("Second Entry").SetDisposition(competitionentry.DispositionIncluded).
		SaveX(fixtureContext)
	ctx := viewer.NewContext(hostMaintenanceContext(t.Context()), viewer.Identity{
		AccountID: 1, EventRoles: map[int]viewer.Role{event.ID: viewer.Producer},
	})
	for revision, kind := range []ProgramItemKind{ProgramItemUpcoming, ProgramItemStarting} {
		takeProgramItem(t, installation, ctx, TakeProgramItemParams{
			EventID: event.ID, SessionID: competition.ID, ExpectedRevision: revision,
			Item: ProgramItem{Kind: kind}, Now: now,
		})
	}

	snapshot, err := installation.Program().LoadProgramControlSnapshot(ctx, event.ID, competition.ID, now)
	if err != nil {
		t.Fatalf("load Program control snapshot: %v", err)
	}
	_, fingerprint, err := installation.LoadCompetitionEntryOrder(ctx, event.ID, competition.ID)
	if err != nil {
		t.Fatalf("load Entry Order: %v", err)
	}
	if snapshot.EntryOrder == nil || snapshot.EntryOrder.Fingerprint != fingerprint ||
		snapshot.EntryOrder.Revision != competition.EntryOrderRevision {
		t.Fatalf("snapshot Entry Order = %+v, want fingerprint %s", snapshot.EntryOrder, fingerprint)
	}
	if snapshot.EntryRevisions[first.ID] != first.Revision ||
		snapshot.EntryRevisions[second.ID] != second.Revision || len(snapshot.EntryRevisions) != 2 {
		t.Fatalf("snapshot Entry revisions = %v", snapshot.EntryRevisions)
	}
	next := snapshot.Channel.Next
	if next.Kind != ProgramItemEntry || next.Title == "" {
		t.Fatalf("snapshot Next = %+v, want an Entry", next)
	}

	// An Entry edit after the snapshot changes its revision, so the guard
	// values of the snapshot no longer pass.
	edited := client.CompetitionEntry.UpdateOneID(second.ID).
		SetName("Second Entry, edited").AddRevision(1).SaveX(fixtureContext)
	take := TakeProgramItemParams{
		EventID: event.ID, SessionID: competition.ID,
		ExpectedRevision: snapshot.Channel.Revision, Item: next,
		ExpectedEntryOrderRevision: snapshot.EntryOrder.Revision,
		EntryOrderFingerprint:      snapshot.EntryOrder.Fingerprint, Now: now,
	}
	err = checkInCommittedCommand(t, installation, ctx, func(command *CommandTx) error {
		return command.Program().CheckTakeProgramItem(ctx, take)
	})
	if !errors.Is(err, ErrEntryOrderPreviewStale) {
		t.Fatalf("Take with the guards of an older snapshot = %v, want %v", err, ErrEntryOrderPreviewStale)
	}
	err = checkInCommittedCommand(t, installation, ctx, func(command *CommandTx) error {
		return command.Program().CheckDeferCompetitionEntry(ctx, DeferCompetitionEntryParams{
			EventID: event.ID, SessionID: competition.ID, EntryID: second.ID,
			ExpectedEntryRevision:   snapshot.EntryRevisions[second.ID],
			ExpectedProgramRevision: snapshot.Channel.Revision, Now: now,
		})
	})
	if !errors.Is(err, ErrCompetitionEntryRevision) {
		t.Fatalf("Defer with the Entry revision of an older snapshot = %v, want %v", err, ErrCompetitionEntryRevision)
	}

	current, err := installation.Program().LoadProgramControlSnapshot(ctx, event.ID, competition.ID, now)
	if err != nil {
		t.Fatalf("reload Program control snapshot: %v", err)
	}
	if current.EntryRevisions[second.ID] != edited.Revision {
		t.Fatalf("snapshot Entry revision = %d, want %d", current.EntryRevisions[second.ID], edited.Revision)
	}
	var title string
	for _, item := range current.Channel.Items {
		if item.Kind == ProgramItemEntry && item.EntryID == second.ID {
			title = item.Title
		}
	}
	if title != edited.Name {
		t.Fatalf("snapshot title = %q, want %q", title, edited.Name)
	}
	take.ExpectedEntryOrderRevision = current.EntryOrder.Revision
	take.EntryOrderFingerprint = current.EntryOrder.Fingerprint
	if taken := takeProgramItem(t, installation, ctx, take); taken.Output.EntryID != next.EntryID {
		t.Fatalf("Take with the current snapshot guards = %+v", taken)
	}
}

func TestProgramControlSnapshotRefusesAnUndeclaredActor(t *testing.T) {
	t.Parallel()
	installation := &SQLite{client: openEntTestClient(t)}
	ctx := systemactor.NewContext(t.Context(), systemactor.Display)
	if _, err := installation.Program().LoadProgramControlSnapshot(ctx, 1, 1, time.Time{}); !errors.Is(
		err, ErrActorNotPermitted,
	) {
		t.Fatalf("snapshot by a Display = %v, want %v", err, ErrActorNotPermitted)
	}
}
