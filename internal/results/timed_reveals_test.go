package results_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dotwaffle/beamers/internal/command"
	"github.com/dotwaffle/beamers/internal/prizegivingtest"
	"github.com/dotwaffle/beamers/internal/prizegivingvalue"
	"github.com/dotwaffle/beamers/internal/results"
	"github.com/dotwaffle/beamers/internal/store"
)

// revealDuration is the duration of the SequentialPodium Reveal that the
// fixture uses.
const revealDuration = 3 * time.Second

// completeTimedReveals runs one host pass for the first Ceremony.
func completeTimedReveals(
	t *testing.T,
	fixture *prizegivingtest.Fixture,
	ctx context.Context,
) (results.TimedRevealOutcome, error) {
	t.Helper()
	return fixture.Results.CompleteTimedReveals(ctx, results.CompleteTimedRevealsInput{
		EventID: fixture.EventID, SessionID: fixture.Ceremonies[0].ID,
		Caller: results.CallerReconciler,
	})
}

// requirePass runs one host pass for the first Ceremony.
func requirePass(
	t *testing.T,
	fixture *prizegivingtest.Fixture,
	want results.TimedRevealOutcome,
) {
	t.Helper()
	outcome, err := completeTimedReveals(t, fixture, t.Context())
	if err != nil || outcome != want {
		t.Fatalf("host pass = %q, %v, want %q", outcome, err, want)
	}
}

// accountPublications counts the publications that record an Account.
func accountPublications(t *testing.T, fixture *prizegivingtest.Fixture) int {
	t.Helper()
	return fixture.Count(t, `SELECT count(*) FROM results_publications WHERE created_by_account_id IS NOT NULL`)
}

// seedAccountReceipt stores an Account receipt with commandID, so a host
// pass with the same ID collides with it.
func seedAccountReceipt(t *testing.T, fixture *prizegivingtest.Fixture, commandID string) {
	t.Helper()
	fixture.Exec(t, `INSERT INTO command_receipts
		(actor_kind, actor_account_id, command_id, payload_hash, action, target_type, target_id, outcome_json, created_at)
		VALUES ('Account', ?, ?, 'seeded', 'SeededCommand', 'Session', '0', '{}', ?)`,
		fixture.Actor.ID, commandID, prizegivingtest.Start)
}

func TestHostPassPublishesWithHostEvidence(t *testing.T) {
	fixture := prizegivingtest.Open(t, prizegivingtest.Options{})
	if fixture.Actor.ID != 1 {
		t.Fatalf("the actor is Account %d, want Account 1", fixture.Actor.ID)
	}
	fixture.TakeAndReveal(t, 0)
	fixture.Clock.Add(revealDuration)
	requirePass(t, fixture, results.TimedRevealPublished)
	publication := fixture.Publication(t, 0)
	if publication.Revision != 1 || publication.CreatedByAccountID != 0 || len(publication.Items) != 1 {
		t.Fatalf("publication = revision %d, creator %d, %d items", publication.Revision, publication.CreatedByAccountID, len(publication.Items))
	}
	if got := accountPublications(t, fixture); got != 0 {
		t.Fatalf("publications with an Account creator = %d, want 0", got)
	}
	if got := fixture.HostReceipts(t); got != 1 {
		t.Fatalf("host receipts = %d, want 1", got)
	}
	if got := fixture.Count(t, `SELECT count(*) FROM audit_entries WHERE action = 'CompleteTimedResultReveal'
		AND actor_kind = 'Host' AND result = 'Succeeded' AND note = 'host user: server'`); got != 1 {
		t.Fatalf("host Audit Entries = %d, want 1", got)
	}
	if got := fixture.Publications.Load(); got != 1 {
		t.Fatalf("publication callbacks = %d, want 1", got)
	}
}

// TestHostPassReadsTheClockAfterTheWriter holds the writer while the clock
// moves, so the pass decides at the clock that it reads after it gets the
// writer.
func TestHostPassReadsTheClockAfterTheWriter(t *testing.T) {
	schedules := []struct {
		name   string
		start  time.Duration
		moveTo time.Duration
		want   results.TimedRevealOutcome
	}{
		{name: "forward", start: revealDuration - time.Second, moveTo: revealDuration, want: results.TimedRevealPublished},
		{name: "back", start: revealDuration, moveTo: revealDuration - 5*time.Second, want: results.TimedRevealNothing},
	}
	for _, schedule := range schedules {
		t.Run(schedule.name, func(t *testing.T) {
			fixture := prizegivingtest.Open(t, prizegivingtest.Options{})
			fixture.TakeAndReveal(t, 0)
			revealedAt := fixture.Clock.Now()
			fixture.Clock.Set(revealedAt.Add(schedule.start))
			holder, err := fixture.Storage.BeginCommand(prizegivingtest.HostContext(t.Context()))
			if err != nil {
				t.Fatalf("hold the writer: %v", err)
			}
			waiting := make(chan struct{})
			results.SetPassSeams(t, func() { close(waiting) }, nil, nil, nil)
			done := make(chan error, 1)
			var outcome results.TimedRevealOutcome
			go func() {
				var passErr error
				outcome, passErr = completeTimedReveals(t, fixture, t.Context())
				done <- passErr
			}()
			<-waiting
			fixture.Clock.Set(revealedAt.Add(schedule.moveTo))
			_ = holder.Rollback()
			if passErr := <-done; passErr != nil || outcome != schedule.want {
				t.Fatalf("host pass = %q, %v, want %q", outcome, passErr, schedule.want)
			}
		})
	}
}

func TestAdvancePublicationRetainsAReleasedItemThatIsNotReady(t *testing.T) {
	a := results.ResultItemRef{Kind: results.ResultItemCompetition, CompetitionSessionID: 1, DisplayOrder: 1}
	b := results.ResultItemRef{Kind: results.ResultItemCompetition, CompetitionSessionID: 2, DisplayOrder: 2}
	input := results.PublicationInput{
		Policy: results.ResultsProgressiveOnReveal,
		Order:  []results.ResultItemRef{a, b},
		States: []results.ResultItemStageState{
			{Ref: a, Status: results.ResultItemRevealing, Release: results.ResultReleaseHeld},
			{Ref: b, Status: results.ResultItemRevealed, Release: results.ResultReleaseReady},
		},
		Current: results.Publication{
			Revision: 1, Status: results.ResultsPublicationPartial, Items: []results.ResultItemRef{a},
		},
	}
	next, changed, err := results.AdvancePublication(input)
	if err != nil || !changed || len(next.Items) != 2 || next.Items[0] != a || next.Items[1] != b {
		t.Fatalf("next manifest = %+v, %t, %v, want A and B", next, changed, err)
	}
	if outstanding := results.OutstandingProgressive(input); len(outstanding) != 1 || outstanding[0] != b {
		t.Fatalf("outstanding = %+v, want only B", outstanding)
	}
}

func TestTwoHostPassesAddAnItemOnce(t *testing.T) {
	fixture := prizegivingtest.Open(t, prizegivingtest.Options{})
	fixture.TakeAndReveal(t, 0)
	fixture.Clock.Add(revealDuration)
	requirePass(t, fixture, results.TimedRevealPublished)
	requirePass(t, fixture, results.TimedRevealNothing)
	if publication := fixture.Publication(t, 0); publication.Revision != 1 {
		t.Fatalf("publication revision = %d, want 1", publication.Revision)
	}
	if got := fixture.HostReceipts(t); got != 1 {
		t.Fatalf("host receipts = %d, want 1", got)
	}
}

// TestHostPassCollisionAndCallerEnd checks each guard of a pass against a
// caller that ends and a command ID that collides.
func TestHostPassCollisionAndCallerEnd(t *testing.T) {
	const fixedID = "complete-timed-reveal-fixed"
	type counts struct {
		calls, receipts, audits int
		revision                int
	}
	prepare := func(t *testing.T) (*prizegivingtest.Fixture, *atomic.Int64) {
		t.Helper()
		fixture := prizegivingtest.Open(t, prizegivingtest.Options{})
		fixture.TakeAndReveal(t, 0)
		fixture.Clock.Add(revealDuration)
		calls := &atomic.Int64{}
		return fixture, calls
	}
	counting := func(calls *atomic.Int64) func(context.Context, command.Plan[results.Publication]) (results.Publication, error) {
		return func(ctx context.Context, plan command.Plan[results.Publication]) (results.Publication, error) {
			calls.Add(1)
			return results.ExecutePass(ctx, plan)
		}
	}
	observe := func(t *testing.T, fixture *prizegivingtest.Fixture, calls *atomic.Int64) counts {
		t.Helper()
		return counts{
			calls:    int(calls.Load()),
			receipts: fixture.Count(t, `SELECT count(*) FROM command_receipts WHERE action = 'CompleteTimedResultReveal'`),
			audits:   fixture.Count(t, `SELECT count(*) FROM audit_entries WHERE action = 'CompleteTimedResultReveal'`),
			revision: fixture.Publication(t, 0).Revision,
		}
	}
	// neverAfter registers no callback, as a callback that runs late does.
	neverAfter := func(context.Context, func()) func() bool { return func() bool { return true } }

	t.Run("live collision", func(t *testing.T) {
		fixture, calls := prepare(t)
		seedAccountReceipt(t, fixture, fixedID)
		ids := []string{"fixed", "second"}
		results.SetPassSeams(t, nil, nil, counting(calls), func() string {
			id := ids[0]
			ids = ids[1:]
			return id
		})
		_, err := completeTimedReveals(t, fixture, t.Context())
		if !errors.Is(err, store.ErrCommandConflict) {
			t.Fatalf("colliding pass error = %v, want %v", err, store.ErrCommandConflict)
		}
		if got, want := observe(t, fixture, calls), (counts{calls: 1, receipts: 0, audits: 1}); got != want {
			t.Fatalf("after the collision = %+v, want %+v", got, want)
		}
		requirePass(t, fixture, results.TimedRevealPublished)
		if got, want := observe(t, fixture, calls), (counts{calls: 2, receipts: 1, audits: 2, revision: 1}); got != want {
			t.Fatalf("after the next pass = %+v, want %+v", got, want)
		}
	})
	t.Run("caller ended before the pass", func(t *testing.T) {
		fixture, calls := prepare(t)
		results.SetPassSeams(t, nil, nil, counting(calls), nil)
		ended, cancel := context.WithCancel(t.Context())
		cancel()
		if _, err := completeTimedReveals(t, fixture, ended); !errors.Is(err, context.Canceled) {
			t.Fatalf("pass of an ended caller = %v, want %v", err, context.Canceled)
		}
		if got := observe(t, fixture, calls); got != (counts{}) {
			t.Fatalf("after the ended caller = %+v, want nothing", got)
		}
	})
	t.Run("caller ends before the admission", func(t *testing.T) {
		fixture, calls := prepare(t)
		ending, cancel := context.WithCancel(t.Context())
		results.SetPassSeams(t, cancel, neverAfter, counting(calls), nil)
		if _, err := completeTimedReveals(t, fixture, ending); !errors.Is(err, context.Canceled) {
			t.Fatalf("pass of an ending caller = %v, want %v", err, context.Canceled)
		}
		if got, want := observe(t, fixture, calls), (counts{calls: 1}); got != want {
			t.Fatalf("after the ending caller = %+v, want %+v", got, want)
		}
	})
	t.Run("caller ends before the admission with a collision", func(t *testing.T) {
		fixture, calls := prepare(t)
		seedAccountReceipt(t, fixture, fixedID)
		ending, cancel := context.WithCancel(t.Context())
		results.SetPassSeams(t, cancel, neverAfter, counting(calls), func() string { return "fixed" })
		if _, err := completeTimedReveals(t, fixture, ending); !errors.Is(err, context.Canceled) {
			t.Fatalf("pass of an ending caller = %v, want %v", err, context.Canceled)
		}
		if got, want := observe(t, fixture, calls), (counts{calls: 1}); got != want {
			t.Fatalf("after the ending caller = %+v, want %+v", got, want)
		}
	})
}

func TestHostPassWritesNothingWithoutWork(t *testing.T) {
	requireNothing := func(t *testing.T, fixture *prizegivingtest.Fixture, want results.TimedRevealOutcome) {
		t.Helper()
		before := fixture.StoredStates(t, 0)
		receipts := fixture.Count(t, `SELECT count(*) FROM command_receipts`)
		audits := fixture.Count(t, `SELECT count(*) FROM audit_entries`)
		requirePass(t, fixture, want)
		if got := fixture.Count(t, `SELECT count(*) FROM command_receipts`); got != receipts {
			t.Fatalf("receipts = %d, want %d", got, receipts)
		}
		if got := fixture.Count(t, `SELECT count(*) FROM audit_entries`); got != audits {
			t.Fatalf("Audit Entries = %d, want %d", got, audits)
		}
		after := fixture.StoredStates(t, 0)
		if len(after) != len(before) || len(after) > 0 && after[0] != before[0] {
			t.Fatalf("stored states = %+v, want %+v", after, before)
		}
	}
	for _, policy := range []results.ReleasePolicy{results.ResultsAllAtCue, results.ResultsAtCeremonyEnd} {
		t.Run(string(policy), func(t *testing.T) {
			fixture := prizegivingtest.Open(t, prizegivingtest.Options{Policy: policy})
			fixture.TakeAndReveal(t, 0)
			fixture.Clock.Add(revealDuration)
			requireNothing(t, fixture, results.TimedRevealNothing)
		})
	}
	t.Run("after publication", func(t *testing.T) {
		fixture := prizegivingtest.Open(t, prizegivingtest.Options{})
		fixture.TakeAndReveal(t, 0)
		fixture.Clock.Add(revealDuration)
		requirePass(t, fixture, results.TimedRevealPublished)
		requireNothing(t, fixture, results.TimedRevealNothing)
	})
	t.Run("not Live", func(t *testing.T) {
		fixture := prizegivingtest.Open(t, prizegivingtest.Options{})
		fixture.TakeAndReveal(t, 0)
		fixture.Clock.Add(revealDuration)
		fixture.Exec(t, `UPDATE sessions SET lifecycle = 'Ended' WHERE id = ?`, fixture.Ceremonies[0].ID)
		requireNothing(t, fixture, results.TimedRevealNotApplicable)
	})
	t.Run("not the Active Event", func(t *testing.T) {
		fixture := prizegivingtest.Open(t, prizegivingtest.Options{})
		fixture.TakeAndReveal(t, 0)
		fixture.Clock.Add(revealDuration)
		fixture.SetActiveEvent(t, nil)
		requireNothing(t, fixture, results.TimedRevealNotApplicable)
	})
}

// TestHostPassStoresTheFloorInReversedOrder uses the stage sequence [A, B]
// and the publication order [B, A]. After the pass publishes A, a step back
// of the clock still shows A as Revealed.
func TestHostPassStoresTheFloorInReversedOrder(t *testing.T) {
	fixture := prizegivingtest.Open(t, prizegivingtest.Options{Reversed: true})
	fixture.TakeAndReveal(t, 0)
	revealedAt := fixture.Clock.Now()
	fixture.Clock.Set(revealedAt.Add(revealDuration))
	requirePass(t, fixture, results.TimedRevealPublished)
	if publication := fixture.Publication(t, 0); len(publication.Items) != 1 ||
		publication.Items[0].CompetitionSessionID != fixture.Ceremonies[0].Competitions[0] ||
		publication.Items[0].DisplayOrder != 2 {
		t.Fatalf("publication items = %+v, want A at position 2", publication.Items)
	}
	earlier := revealedAt.Add(time.Second)
	channel, err := fixture.Storage.LoadProgramChannelAt(
		prizegivingtest.HostContext(t.Context()), fixture.EventID, fixture.Ceremonies[0].ID, earlier,
	)
	if err != nil {
		t.Fatalf("load Program Channel: %v", err)
	}
	if output := channel.Output.Result; output == nil || output.Status != prizegivingvalue.StageRevealed {
		t.Fatalf("Program Output after a step back of the clock = %+v, want Revealed", output)
	}
	stored := fixture.StoredStates(t, 0)
	if len(stored) != 1 || stored[0].DisplayOrder != 1 ||
		stored[0].EffectiveAt(earlier).Status != prizegivingvalue.StageRevealed {
		t.Fatalf("stored A = %+v, want Revealed with its stage position", stored)
	}
}

func TestOutstandingProgressiveComparesIdentity(t *testing.T) {
	a := results.ResultItemRef{Kind: results.ResultItemCompetition, CompetitionSessionID: 1, DisplayOrder: 1}
	b := results.ResultItemRef{Kind: results.ResultItemCompetition, CompetitionSessionID: 2, DisplayOrder: 2}
	publishedB := b
	publishedB.DisplayOrder = 5
	outstanding := results.OutstandingProgressive(results.PublicationInput{
		Policy: results.ResultsProgressiveOnReveal,
		Order:  []results.ResultItemRef{a, b},
		States: []results.ResultItemStageState{
			{Ref: a, Status: results.ResultItemRevealed, Release: results.ResultReleaseReady},
			{Ref: b, Status: results.ResultItemRevealed, Release: results.ResultReleaseReady},
		},
		Current: results.Publication{
			Revision: 1, Status: results.ResultsPublicationPartial, Items: []results.ResultItemRef{publishedB},
		},
	})
	if len(outstanding) != 1 || outstanding[0] != a {
		t.Fatalf("outstanding = %+v, want only A", outstanding)
	}
}
