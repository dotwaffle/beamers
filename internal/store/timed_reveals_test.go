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
	"github.com/dotwaffle/beamers/internal/systemactor"
	"github.com/dotwaffle/beamers/internal/viewer"
)

// timedRevealFixture is one Active Event with a Live Ceremony whose Locked
// progressive plan holds two Competition Results, A and B, in the stage
// sequence [A, B].
type timedRevealFixture struct {
	client       *ent.Client
	installation *SQLite
	eventID      int
	ceremonyID   int
	locationID   int
	refA, refB   prizegivingvalue.ItemRef
	started      time.Time
}

// timedRevealFixtureOptions selects the shape of a timedRevealFixture.
type timedRevealFixtureOptions struct {
	// reversed sets the publication order [B, A].
	reversed bool
	policy   prizegiving.ReleasePolicy
	states   func(fixture *timedRevealFixture) []prizegivingvalue.StageState
	// outputA makes A the Program Output of the Ceremony.
	outputA bool
}

func newTimedRevealFixture(t *testing.T, options timedRevealFixtureOptions) *timedRevealFixture {
	t.Helper()
	client := openEntTestClient(t)
	fixture := &timedRevealFixture{
		client: client, installation: &SQLite{client: client},
		started: time.Date(2026, 8, 21, 14, 1, 0, 0, time.UTC),
	}
	ctx := fixture.host(t)
	event := createSchemaTestEvent(t, client)
	fixture.eventID = event.ID
	client.Installation.Create().SetActiveEventID(event.ID).SaveX(ctx)
	client.Rundown.Create().SetEventID(event.ID).SaveX(ctx)
	location := client.Location.Create().SetEventID(event.ID).SaveX(ctx)
	fixture.locationID = location.ID
	competitions := [2]*ent.Session{
		createPublishedResultsSession(t, client, event.ID, sessionpublishedversion.TypeCompetition, "A"),
		createPublishedResultsSession(t, client, event.ID, sessionpublishedversion.TypeCompetition, "B"),
	}
	sources := make([]prizegivingvalue.CompetitionLock, 0, 2)
	for _, competition := range competitions {
		transaction := beginCommand(t, fixture.installation, fixture.producer(t))
		draft, err := transaction.SaveCompetitionResultsDraft(fixture.producer(t), SaveCompetitionResultsDraftParams{
			EventID: event.ID, SessionID: competition.ID,
			Disposition: "Publish", ScoreType: "None",
			ScoreVisibility: "Public", ScoreRequirement: "Optional",
			ScoreInterpretation: "Informational", CreatedByAccountID: 1,
			Now: time.Date(2026, 8, 21, 13, 0, 0, 0, time.UTC),
		})
		if err != nil {
			t.Fatalf("save Results Draft: %v", err)
		}
		if err = transaction.Commit(); err != nil {
			t.Fatalf("commit Results Draft: %v", err)
		}
		sources = append(sources, prizegivingvalue.CompetitionLock{
			SessionID: competition.ID, DraftID: draft.ID,
			DraftRevision: draft.Revision, Disposition: draft.Disposition,
		})
	}
	fixture.refA = prizegivingvalue.ItemRef{
		Kind: prizegivingvalue.ItemCompetitionResults, CompetitionSessionID: competitions[0].ID, DisplayOrder: 1,
	}
	fixture.refB = prizegivingvalue.ItemRef{
		Kind: prizegivingvalue.ItemCompetitionResults, CompetitionSessionID: competitions[1].ID, DisplayOrder: 2,
	}
	publicationOrder := []prizegivingvalue.ItemRef{fixture.refA, fixture.refB}
	if options.reversed {
		reversedA, reversedB := fixture.refA, fixture.refB
		reversedB.DisplayOrder, reversedA.DisplayOrder = 1, 2
		publicationOrder = []prizegivingvalue.ItemRef{reversedB, reversedA}
	}
	ceremonyCreate := client.Session.Create().
		SetEventID(event.ID).
		SetLifecycle(session.LifecycleLive)
	if options.outputA {
		ceremonyCreate.
			SetProgramOutputKind(session.ProgramOutputKindResult).
			SetProgramOutputResult(prizegivingvalue.ProgramOutput{ItemRef: fixture.refA})
	}
	ceremony := ceremonyCreate.SaveX(ctx)
	fixture.ceremonyID = ceremony.ID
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
		SetSnapshotJSON(`{"type":"Ceremony","location_ids":[` + strconv.Itoa(location.ID) + `]}`).
		SaveX(ctx)
	policy := options.policy
	if policy == "" {
		policy = prizegiving.ReleasePolicyProgressiveOnReveal
	}
	var states []prizegivingvalue.StageState
	if options.states != nil {
		states = options.states(fixture)
	}
	client.Prizegiving.Create().
		SetEventID(event.ID).
		SetCeremonySessionID(ceremony.ID).
		SetRevision(1).
		SetLocked(true).
		SetReleasePolicy(policy).
		SetPreflightLock(prizegivingvalue.Lock{
			PlanRevision:       1,
			ReleasePolicy:      prizegivingvalue.ReleasePolicy(policy),
			CompetitionSources: sources,
			Sequence: []prizegivingvalue.LockedItem{
				{Item: prizegivingvalue.Item{ItemRef: fixture.refA, RevealMethod: "Static"}},
				{Item: prizegivingvalue.Item{ItemRef: fixture.refB, RevealMethod: "Static"}},
			},
			PublicationOrder: publicationOrder,
		}).
		SetItemStates(states).
		SetCreatedByAccountID(1).
		SaveX(ctx)
	return fixture
}

// revealing returns a stored Revealing state of ref that started at the
// fixture start with the duration d.
// host returns the host maintenance context of the test.
func (fixture *timedRevealFixture) host(tb testing.TB) context.Context {
	tb.Helper()
	return hostMaintenanceContext(tb.Context())
}

// producer returns the context of a Producer of the Event of the fixture.
func (fixture *timedRevealFixture) producer(tb testing.TB) context.Context {
	tb.Helper()
	return viewer.NewContext(fixture.host(tb), viewer.Identity{
		AccountID: 1, EventRoles: map[int]viewer.Role{fixture.eventID: viewer.Producer},
	})
}

func (fixture *timedRevealFixture) revealing(ref prizegivingvalue.ItemRef, d time.Duration) prizegivingvalue.StageState {
	return prizegivingvalue.StageState{
		ItemRef: ref, Status: prizegivingvalue.StageRevealing,
		Release: prizegivingvalue.ReleaseHeld, RevealStartedAt: fixture.started,
		RevealDurationNanos: int64(d),
	}
}

func (fixture *timedRevealFixture) scan(t *testing.T, at time.Time, deferred map[int]bool) TimedRevealScan {
	t.Helper()
	scan, err := fixture.installation.Program().LoadTimedRevealCandidates(fixture.host(t), TimedRevealScanParams{
		At: at, Deferred: deferred,
	})
	if err != nil {
		t.Fatalf("load timed Reveal candidates: %v", err)
	}
	return scan
}

func (fixture *timedRevealFixture) storedStates(t *testing.T) []prizegivingvalue.StageState {
	t.Helper()
	return fixture.client.Prizegiving.Query().
		Where(prizegiving.CeremonySessionIDEQ(fixture.ceremonyID)).
		OnlyX(fixture.host(t)).ItemStates
}

func (fixture *timedRevealFixture) operationRevision(t *testing.T) int {
	t.Helper()
	return fixture.client.Prizegiving.Query().
		Where(prizegiving.CeremonySessionIDEQ(fixture.ceremonyID)).
		OnlyX(fixture.host(t)).OperationRevision
}

func findCeremony(scan TimedRevealScan, sessionID int) (TimedRevealCeremony, bool) {
	for _, entry := range scan.Ceremonies {
		if entry.SessionID == sessionID {
			return entry, true
		}
	}
	return TimedRevealCeremony{}, false
}

func findStageState(states []PrizegivingStageState, ref prizegivingvalue.ItemRef) (PrizegivingStageState, bool) {
	for _, state := range states {
		if state.Ref.Kind == ref.Kind && state.Ref.CompetitionSessionID == ref.CompetitionSessionID {
			return state, true
		}
	}
	return PrizegivingStageState{}, false
}

func TestTimedRevealCandidatesCoverOnlyEligibleCeremonies(t *testing.T) {
	fixture := newTimedRevealFixture(t, timedRevealFixtureOptions{})
	at := fixture.started
	if _, found := findCeremony(fixture.scan(t, at, nil), fixture.ceremonyID); !found {
		t.Fatal("the eligible Ceremony is absent")
	}
	t.Run("another Event", func(t *testing.T) {
		other := createSchemaTestEvent(t, fixture.client)
		fixture.client.Installation.Update().SetActiveEventID(other.ID).ExecX(fixture.host(t))
		defer fixture.client.Installation.Update().SetActiveEventID(fixture.eventID).ExecX(fixture.host(t))
		if _, found := findCeremony(fixture.scan(t, at, nil), fixture.ceremonyID); found {
			t.Fatal("a Ceremony of an Event that is not active is present")
		}
	})
	t.Run("not Live", func(t *testing.T) {
		fixture.client.Session.UpdateOneID(fixture.ceremonyID).SetLifecycle(session.LifecycleEnded).ExecX(fixture.host(t))
		defer fixture.client.Session.UpdateOneID(fixture.ceremonyID).SetLifecycle(session.LifecycleLive).ExecX(fixture.host(t))
		if _, found := findCeremony(fixture.scan(t, at, nil), fixture.ceremonyID); found {
			t.Fatal("a Ceremony that is not Live is present")
		}
	})
	t.Run("not Locked", func(t *testing.T) {
		fixture.client.Prizegiving.Update().SetLocked(false).ExecX(fixture.host(t))
		defer fixture.client.Prizegiving.Update().SetLocked(true).ExecX(fixture.host(t))
		if _, found := findCeremony(fixture.scan(t, at, nil), fixture.ceremonyID); found {
			t.Fatal("a Ceremony whose plan is not Locked is present")
		}
	})
}

// TestTimedRevealCandidatesAgreeWithTheProjection pauses a Reveal at T+1 s
// with a Replace Override that expires at T+3 s, with no write after it. The
// candidate state equals the Program Channel state at the same instant.
func TestTimedRevealCandidatesAgreeWithTheProjection(t *testing.T) {
	const duration = 5 * time.Second
	fixture := newTimedRevealFixture(t, timedRevealFixtureOptions{
		outputA: true,
		states: func(fixture *timedRevealFixture) []prizegivingvalue.StageState {
			return []prizegivingvalue.StageState{fixture.revealing(fixture.refA, duration)}
		},
	})
	display := fixture.client.Display.Create().SetName("Program").SetEnrolledAt(fixture.started).SaveX(fixture.host(t))
	fixture.client.DisplayAssignment.Create().
		SetDisplayID(display.ID).SetEventID(fixture.eventID).SetLocationID(fixture.locationID).
		SetViewKey("competition-output").SetDisplayGroupKeys([]string{"main"}).
		SaveX(fixture.host(t))
	activatePriorityOverride(t, fixture.installation, fixture.producer(t), ActivatePriorityOverrideParams{
		EventID: fixture.eventID,
		Target:  DisplayOverrideTarget{Type: DisplayOverrideTargetProgramChannel, ID: fixture.ceremonyID},
		Kind:    DisplayOverrideUrgentNotice, Presentation: DisplayOverrideReplace,
		Text: "Full", Duration: 2 * time.Second, Now: fixture.started.Add(time.Second), WriterAt: fixture.started.Add(time.Second),
	})
	if stored := fixture.storedStates(t)[0]; stored.RevealPausedAt.IsZero() {
		t.Fatalf("the Override did not pause the Reveal: %+v", stored)
	}
	completion := fixture.started.Add(duration + 2*time.Second)
	for _, at := range []time.Time{completion.Add(-time.Nanosecond), completion} {
		entry, found := findCeremony(fixture.scan(t, at, nil), fixture.ceremonyID)
		if !found || entry.Err != nil {
			t.Fatalf("candidate at %v = %+v", at, entry)
		}
		candidate, _ := findStageState(entry.States, fixture.refA)
		channel, err := fixture.installation.LoadProgramChannelAt(fixture.host(t), fixture.eventID, fixture.ceremonyID, at)
		if err != nil {
			t.Fatalf("load Program Channel: %v", err)
		}
		var projected PrizegivingStageState
		for _, item := range channel.Items {
			if item.Result != nil && item.Result.Ref == candidate.Ref {
				projected = PrizegivingStageState{
					Ref: item.Result.Ref, Status: item.Result.Status, Release: item.Result.Release,
					TakenAt: item.Result.TakenAt, RevealStartedAt: item.Result.RevealStartedAt,
					RevealDuration: item.Result.RevealDuration, RevealPausedAt: item.Result.RevealPausedAt,
					RevealPausedDuration: item.Result.RevealPausedDuration,
					RevealCompletedAt:    item.Result.RevealCompletedAt, SkippedAt: item.Result.SkippedAt,
				}
			}
		}
		if candidate != projected {
			t.Fatalf("candidate at %v = %+v, projection = %+v", at, candidate, projected)
		}
	}
	entry, _ := findCeremony(fixture.scan(t, completion, nil), fixture.ceremonyID)
	if state, _ := findStageState(entry.States, fixture.refA); state.Status != prizegivingvalue.StageRevealed {
		t.Fatalf("candidate at the completion = %+v, want Revealed", state)
	}
}

func TestTimedRevealCandidatesKeepAStoredRevealedItem(t *testing.T) {
	fixture := newTimedRevealFixture(t, timedRevealFixtureOptions{
		states: func(fixture *timedRevealFixture) []prizegivingvalue.StageState {
			revealed := fixture.revealing(fixture.refA, time.Second).EffectiveAt(fixture.started.Add(time.Second))
			return []prizegivingvalue.StageState{revealed}
		},
	})
	entry, found := findCeremony(fixture.scan(t, fixture.started.Add(time.Minute), nil), fixture.ceremonyID)
	if !found {
		t.Fatal("the Ceremony is absent")
	}
	state, found := findStageState(entry.States, fixture.refA)
	if !found || state.Status != prizegivingvalue.StageRevealed {
		t.Fatalf("stored Revealed item in the candidate = %+v, %t", state, found)
	}
}

func TestTimedRevealCandidatesIsolateACeremonyError(t *testing.T) {
	first := newTimedRevealFixture(t, timedRevealFixtureOptions{
		states: func(fixture *timedRevealFixture) []prizegivingvalue.StageState {
			return []prizegivingvalue.StageState{fixture.revealing(fixture.refA, time.Second)}
		},
	})
	second := addTimedRevealCeremony(t, first)
	failure := errors.New("coverage load failed")
	setStageStateFault(t, func(sessionID int) error {
		if sessionID == first.ceremonyID {
			return failure
		}
		return nil
	})
	scan := first.scan(t, first.started.Add(time.Minute), nil)
	failed, found := findCeremony(scan, first.ceremonyID)
	if !found || !errors.Is(failed.Err, failure) {
		t.Fatalf("failing Ceremony entry = %+v", failed)
	}
	healthy, found := findCeremony(scan, second)
	if !found || healthy.Err != nil || len(healthy.States) != 1 {
		t.Fatalf("healthy Ceremony entry = %+v", healthy)
	}
}

// TestTimedRevealCandidatesIsolateAMalformedPlan stores Result Item states
// that do not decode in one Ceremony. Only the entry of that Ceremony fails,
// and the scan loads the healthy Ceremony.
func TestTimedRevealCandidatesIsolateAMalformedPlan(t *testing.T) {
	first := newTimedRevealFixture(t, timedRevealFixtureOptions{
		states: func(fixture *timedRevealFixture) []prizegivingvalue.StageState {
			return []prizegivingvalue.StageState{fixture.revealing(fixture.refA, time.Second)}
		},
	})
	second := addTimedRevealCeremony(t, first)
	if _, err := first.client.ExecContext(first.host(t),
		`UPDATE prizegivings SET item_states = 'not JSON' WHERE ceremony_session_id = ?`, first.ceremonyID,
	); err != nil {
		t.Fatalf("store malformed Result Item states: %v", err)
	}
	scan := first.scan(t, first.started.Add(time.Minute), nil)
	failed, found := findCeremony(scan, first.ceremonyID)
	if !found || failed.Err == nil {
		t.Fatalf("malformed Ceremony entry = %+v", failed)
	}
	healthy, found := findCeremony(scan, second)
	if !found || healthy.Err != nil || len(healthy.States) != 1 {
		t.Fatalf("healthy Ceremony entry = %+v", healthy)
	}
}

func TestTimedRevealCandidatesSkipDeferredCeremonies(t *testing.T) {
	fixture := newTimedRevealFixture(t, timedRevealFixtureOptions{
		states: func(fixture *timedRevealFixture) []prizegivingvalue.StageState {
			return []prizegivingvalue.StageState{fixture.revealing(fixture.refA, time.Second)}
		},
	})
	calls := 0
	setStageStateFault(t, func(int) error {
		calls++
		return errors.New("coverage load failed")
	})
	scan := fixture.scan(t, fixture.started.Add(time.Minute), map[int]bool{fixture.ceremonyID: true})
	entry, found := findCeremony(scan, fixture.ceremonyID)
	if !found || !entry.Deferred || entry.Err != nil || entry.States != nil {
		t.Fatalf("deferred Ceremony entry = %+v", entry)
	}
	if calls != 0 {
		t.Fatalf("the deferred Ceremony was derived %d times", calls)
	}
}

// addTimedRevealCeremony adds a second Live Ceremony with a Locked plan and
// one Revealing item to the Event of fixture, and returns its Session ID.
func addTimedRevealCeremony(t *testing.T, fixture *timedRevealFixture) int {
	t.Helper()
	ceremony := createPublishedResultsSession(t, fixture.client, fixture.eventID, sessionpublishedversion.TypeCeremony, "Second")
	fixture.client.Session.UpdateOneID(ceremony.ID).SetLifecycle(session.LifecycleLive).ExecX(fixture.host(t))
	fixture.client.Prizegiving.Create().
		SetEventID(fixture.eventID).
		SetCeremonySessionID(ceremony.ID).
		SetRevision(1).
		SetLocked(true).
		SetPreflightLock(prizegivingvalue.Lock{
			PlanRevision: 1, ReleasePolicy: prizegivingvalue.ReleaseProgressiveOnReveal,
			PublicationOrder: []prizegivingvalue.ItemRef{fixture.refB},
		}).
		SetItemStates([]prizegivingvalue.StageState{fixture.revealing(fixture.refB, time.Second)}).
		SetCreatedByAccountID(1).
		SaveX(fixture.host(t))
	return ceremony.ID
}

func (fixture *timedRevealFixture) settle(t *testing.T, at time.Time, refs ...prizegivingvalue.ItemRef) error {
	t.Helper()
	transaction := beginCommand(t, fixture.installation, fixture.host(t))
	items := make([]PrizegivingResultItemRef, 0, len(refs))
	for _, ref := range refs {
		items = append(items, prizegivingItemRef(ref))
	}
	_, err := transaction.Results().SettleTimedReveals(fixture.host(t), SettleTimedRevealsParams{
		EventID: fixture.eventID, SessionID: fixture.ceremonyID, Items: items, ObservedAt: at,
	})
	if err != nil {
		_ = transaction.Rollback()
		return err
	}
	if commitErr := transaction.Commit(); commitErr != nil {
		t.Fatalf("commit settlement: %v", commitErr)
	}
	return nil
}

// TestSettleTimedRevealsMatchesByIdentity uses the stage sequence [A, B] and
// the publication order [B, A], so the publication ref of A has the display
// order 2 and its stored stage ref has the display order 1.
func TestSettleTimedRevealsMatchesByIdentity(t *testing.T) {
	fixture := newTimedRevealFixture(t, timedRevealFixtureOptions{
		reversed: true,
		states: func(fixture *timedRevealFixture) []prizegivingvalue.StageState {
			return []prizegivingvalue.StageState{
				fixture.revealing(fixture.refA, time.Second),
				fixture.revealing(fixture.refB, time.Hour),
			}
		},
	})
	published := fixture.refA
	published.DisplayOrder = 2
	if err := fixture.settle(t, fixture.started.Add(time.Second), published); err != nil {
		t.Fatalf("settle A by its publication ref: %v", err)
	}
	states := fixture.storedStates(t)
	if states[0].ItemRef != fixture.refA || states[0].Status != prizegivingvalue.StageRevealed {
		t.Fatalf("stored A = %+v, want Revealed with its stage ref", states[0])
	}
	if states[1] != fixture.revealing(fixture.refB, time.Hour) {
		t.Fatalf("stored B = %+v, want it unchanged", states[1])
	}
}

func TestSettleTimedRevealsFailsWhenAnItemStaysUnsettled(t *testing.T) {
	newFixture := func(t *testing.T) *timedRevealFixture {
		t.Helper()
		return newTimedRevealFixture(t, timedRevealFixtureOptions{
			states: func(fixture *timedRevealFixture) []prizegivingvalue.StageState {
				return []prizegivingvalue.StageState{
					fixture.revealing(fixture.refA, time.Second),
					fixture.revealing(fixture.refB, time.Hour),
				}
			},
		})
	}
	t.Run("derived Revealing", func(t *testing.T) {
		fixture := newFixture(t)
		if err := fixture.settle(t, fixture.started.Add(time.Minute), fixture.refB); !errors.Is(err, ErrTimedRevealFloor) {
			t.Fatalf("settle a Revealing item = %v, want %v", err, ErrTimedRevealFloor)
		}
	})
	t.Run("not in the plan", func(t *testing.T) {
		fixture := newFixture(t)
		missing := prizegivingvalue.ItemRef{Kind: prizegivingvalue.ItemEventAward, AwardKey: "missing", DisplayOrder: 3}
		if err := fixture.settle(t, fixture.started.Add(time.Minute), missing); !errors.Is(err, ErrTimedRevealFloor) {
			t.Fatalf("settle a missing item = %v, want %v", err, ErrTimedRevealFloor)
		}
	})
	t.Run("one change and no revision", func(t *testing.T) {
		fixture := newFixture(t)
		sessionRevision := fixture.client.Session.GetX(fixture.host(t), fixture.ceremonyID).ProgramOutputRevision
		operationRevision := fixture.operationRevision(t)
		at := fixture.started.Add(time.Minute)
		if err := fixture.settle(t, at, fixture.refA); err != nil {
			t.Fatalf("settle A: %v", err)
		}
		states := fixture.storedStates(t)
		if states[0] != fixture.revealing(fixture.refA, time.Second).EffectiveAt(at) {
			t.Fatalf("settled A = %+v", states[0])
		}
		if states[1] != fixture.revealing(fixture.refB, time.Hour) {
			t.Fatalf("unnamed B = %+v, want it unchanged", states[1])
		}
		if err := fixture.settle(t, at, fixture.refA); err != nil {
			t.Fatalf("settle an already Revealed A: %v", err)
		}
		if got := fixture.operationRevision(t); got != operationRevision {
			t.Fatalf("operation revision = %d, want %d", got, operationRevision)
		}
		if got := fixture.client.Session.GetX(fixture.host(t), fixture.ceremonyID).ProgramOutputRevision; got != sessionRevision {
			t.Fatalf("Program Output revision = %d, want %d", got, sessionRevision)
		}
	})
}

func TestTimedRevealEntrypointsAdmitOnlyHostMaintenance(t *testing.T) {
	fixture := newTimedRevealFixture(t, timedRevealFixtureOptions{})
	contexts := map[string]context.Context{
		"viewer":         fixture.producer(t),
		"command replay": systemactor.NewContext(t.Context(), systemactor.CommandReplay),
	}
	for name, ctx := range contexts {
		t.Run(name, func(t *testing.T) {
			if _, err := fixture.installation.Program().LoadTimedRevealCandidates(ctx, TimedRevealScanParams{At: fixture.started}); !errors.Is(err, ErrActorNotPermitted) {
				t.Fatalf("LoadTimedRevealCandidates error = %v, want %v", err, ErrActorNotPermitted)
			}
			// The transaction begins as the host. Only the settlement runs as
			// the refused actor.
			transaction := beginCommand(t, fixture.installation, fixture.host(t)) //nolint:contextcheck // The refused actor is ctx, not the transaction.
			_, err := transaction.Results().SettleTimedReveals(ctx, SettleTimedRevealsParams{
				EventID: fixture.eventID, SessionID: fixture.ceremonyID, ObservedAt: fixture.started,
			})
			_ = transaction.Rollback()
			if !errors.Is(err, ErrActorNotPermitted) {
				t.Fatalf("SettleTimedReveals error = %v, want %v", err, ErrActorNotPermitted)
			}
		})
	}
}
