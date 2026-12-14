package results_test

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"

	"github.com/dotwaffle/beamers/internal/command"
	"github.com/dotwaffle/beamers/internal/prizegivingtest"
	"github.com/dotwaffle/beamers/internal/programcontrol"
	"github.com/dotwaffle/beamers/internal/results"
	"github.com/dotwaffle/beamers/internal/sessioncontrol"
)

const (
	lossCounter       = "beamers.program.timed_reveal.cancel_losses"
	settlementCounter = "beamers.program.timed_reveal.crew_settlements"
	lossLog           = "Cancel left completed timed Results unpublished"
)

// ceremonyID is the Session ID of the first Ceremony of a fixture.
func ceremonyID(fixture *prizegivingtest.Fixture) int {
	return fixture.Ceremonies[0].ID
}

// resolveB stores B as Revealed with no publication, so that End needs
// only A.
func resolveB(t *testing.T, fixture *prizegivingtest.Fixture) {
	t.Helper()
	fixture.TakeItem(t, 0, 1)
	fixture.Act(t, 0, programcontrol.ResultSkipToFinal)
	fixture.TakeItem(t, 0, 0)
}

// revealAUntilDue reveals A and moves the clock to its completion.
func revealAUntilDue(t *testing.T, fixture *prizegivingtest.Fixture) {
	t.Helper()
	fixture.Act(t, 0, programcontrol.ResultReveal)
	fixture.Clock.Add(revealDuration)
}

// failPasses makes every host pass fail with a render failure.
func failPasses(t *testing.T) {
	t.Helper()
	results.SetPassSeams(t, nil, nil, func(
		context.Context,
		command.Plan[results.Publication],
	) (results.Publication, error) {
		return results.Publication{}, errors.New("render failure")
	}, nil)
}

func requireLossCount(t *testing.T, observed *observedTelemetry, known bool, want int64) {
	t.Helper()
	if got := observed.sum(t, lossCounter, attribute.Bool("known", known)); got != want {
		t.Fatalf("Cancel losses known=%t = %d, want %d", known, got, want)
	}
}

func requireNoLoss(t *testing.T, observed *observedTelemetry) {
	t.Helper()
	if got := observed.sum(t, lossCounter); got != 0 {
		t.Fatalf("Cancel losses = %d, want 0", got)
	}
	if logs := observed.log(); strings.Contains(logs, lossLog) {
		t.Fatalf("logs hold a Cancel loss:\n%s", logs)
	}
}

func TestCancelAfterCompletionPublishesFirst(t *testing.T) {
	fixture := prizegivingtest.Open(t, prizegivingtest.Options{})
	observed := observeTelemetry(t, fixture)
	fixture.TakeAndReveal(t, 0)
	fixture.Clock.Add(revealDuration)
	if _, err := fixture.Sessions.Cancel(t.Context(), fixture.Actor, fixture.CancelInput(t, ceremonyID(fixture))); err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	requireHostPublished(t, fixture)
	if got := fixture.Lifecycle(t, ceremonyID(fixture)); got != "Canceled" {
		t.Fatalf("Ceremony lifecycle = %s, want Canceled", got)
	}
	requireNoLoss(t, observed)
}

// TestEndAfterExpiredCoverage pauses the Reveal of A at T+1 s with an
// Override that expires at T+3 s. No write follows, so the stored state of
// A stays paused. End at T+D+3 s lets the host store A as Revealed first.
func TestEndAfterExpiredCoverage(t *testing.T) {
	fixture := prizegivingtest.Open(t, prizegivingtest.Options{})
	fixture.AddProgramDisplay(t, 0)
	resolveB(t, fixture)
	fixture.Act(t, 0, programcontrol.ResultReveal)
	revealedAt := fixture.Clock.Now()
	fixture.Clock.Set(revealedAt.Add(time.Second))
	fixture.ReplaceProgramOutput(t, 0, 2*time.Second)
	if stored := fixture.StoredStates(t, 0); stored[len(stored)-1].RevealPausedAt.IsZero() {
		t.Fatalf("the Override did not pause the Reveal: %+v", stored)
	}
	fixture.Clock.Set(revealedAt.Add(revealDuration + 3*time.Second))
	if _, err := fixture.Sessions.End(t.Context(), fixture.Actor, fixture.EndInput(t, ceremonyID(fixture))); err != nil {
		t.Fatalf("End: %v", err)
	}
	if !fixture.AddedByHost(t, fixture.Ceremonies[0].Competitions[0]) {
		t.Fatal("an Account revision added A")
	}
	if got := fixture.HostReceipts(t); got != 1 {
		t.Fatalf("host receipts = %d, want 1", got)
	}
	for _, state := range fixture.StoredStates(t, 0) {
		if state.Status != "Revealed" {
			t.Fatalf("stored state = %+v, want Revealed", state)
		}
	}
}

// TestEndAgreesWithTheChannelAfterExpiredCoverage uses the schedule of
// TestEndAfterExpiredCoverage under AtCeremonyEnd. The Override pauses A at
// T+1 s until its expiry at T+3 s, and no write follows. The channel and
// End both derive A from the stored pause and its horizon, so both find A
// Revealed at T+D+3 s, and the AtCeremonyEnd publication holds A.
func TestEndAgreesWithTheChannelAfterExpiredCoverage(t *testing.T) {
	fixture := prizegivingtest.Open(t, prizegivingtest.Options{Policy: results.ResultsAtCeremonyEnd})
	fixture.AddProgramDisplay(t, 0)
	resolveB(t, fixture)
	fixture.Act(t, 0, programcontrol.ResultReveal)
	revealedAt := fixture.Clock.Now()
	fixture.Clock.Set(revealedAt.Add(time.Second))
	fixture.ReplaceProgramOutput(t, 0, 2*time.Second)
	if stored := fixture.StoredStates(t, 0); stored[len(stored)-1].RevealPausedAt.IsZero() {
		t.Fatalf("the Override did not pause the Reveal: %+v", stored)
	}
	// A completes at T+D+2 s.
	fixture.Clock.Set(revealedAt.Add(revealDuration + 2*time.Second - time.Nanosecond))
	if output := fixture.Current(t, 0).Channel.Output.Result; output == nil || output.Status != "Revealing" {
		t.Fatalf("Program Output before completion = %+v, want Revealing", output)
	}
	_, err := fixture.Sessions.End(t.Context(), fixture.Actor, fixture.EndInput(t, ceremonyID(fixture)))
	if !errors.Is(err, sessioncontrol.ErrPrizegivingResultsUnresolved) {
		t.Fatalf("End before completion = %v, want %v", err, sessioncontrol.ErrPrizegivingResultsUnresolved)
	}
	fixture.Clock.Set(revealedAt.Add(revealDuration + 3*time.Second))
	passes := countPasses(t)
	if output := fixture.Current(t, 0).Channel.Output.Result; output == nil || output.Status != "Revealed" {
		t.Fatalf("Program Output = %+v, want Revealed", output)
	}
	if _, err = fixture.Sessions.End(t.Context(), fixture.Actor, fixture.EndInput(t, ceremonyID(fixture))); err != nil {
		t.Fatalf("End with no reconciling write: %v", err)
	}
	if passes.Load() != 0 {
		t.Fatalf("passes = %d, want none under AtCeremonyEnd", passes.Load())
	}
	publication := fixture.Publication(t, 0)
	if publication.Status != "Final" || len(publication.Items) != 2 {
		t.Fatalf("publication = %+v, want Final with A and B", publication)
	}
}

func TestEndAndCancelOfACompetitionSessionSkipTheCheck(t *testing.T) {
	fixture := prizegivingtest.Open(t, prizegivingtest.Options{})
	passes := countPasses(t)
	competitions := fixture.Ceremonies[0].Competitions
	for index, sessionID := range competitions {
		if _, err := fixture.Sessions.Start(t.Context(), fixture.Actor, sessioncontrol.StartInput{
			EventID: fixture.EventID, SessionID: sessionID,
			CommandID: "start-competition-" + strconv.Itoa(index),
		}); err != nil {
			t.Fatalf("start Competition: %v", err)
		}
	}
	if _, err := fixture.Sessions.End(t.Context(), fixture.Actor, fixture.EndInput(t, competitions[0])); err != nil {
		t.Fatalf("End of a Competition Session: %v", err)
	}
	if _, err := fixture.Sessions.Cancel(t.Context(), fixture.Actor, fixture.CancelInput(t, competitions[1])); err != nil {
		t.Fatalf("Cancel of a Competition Session: %v", err)
	}
	if passes.Load() != 0 {
		t.Fatalf("passes = %d, want 0", passes.Load())
	}
}

// TestCancelKeepsItsReserveWhenAPassTimesOut blocks every pass until its
// deadline. A pass gets the request deadline less the 3 s reserve, and it
// needs 1 s more than the reserve to start. A budget of 6 s leaves time for
// one pass and the reserve. After that pass, less than the reserve and one
// pass is left, so no second pass starts. A budget of 3.5 s leaves time for
// the reserve only, so no pass starts.
func TestCancelKeepsItsReserveWhenAPassTimesOut(t *testing.T) {
	const reserve = 3 * time.Second
	for name, test := range map[string]struct {
		budget time.Duration
		passes int
	}{
		"one pass": {budget: 6 * time.Second, passes: 1},
		"no pass":  {budget: 3500 * time.Millisecond, passes: 0},
	} {
		t.Run(name, func(t *testing.T) {
			fixture := prizegivingtest.Open(t, prizegivingtest.Options{})
			observed := observeTelemetry(t, fixture)
			fixture.TakeAndReveal(t, 0)
			fixture.Clock.Add(revealDuration)
			var mu sync.Mutex
			var deadlines []time.Time
			results.SetPassSeams(t, nil, nil, func(
				ctx context.Context,
				_ command.Plan[results.Publication],
			) (results.Publication, error) {
				deadline, _ := ctx.Deadline()
				mu.Lock()
				deadlines = append(deadlines, deadline)
				mu.Unlock()
				<-ctx.Done()
				return results.Publication{}, context.Cause(ctx)
			}, nil)
			// The input reads the database, so it is built before the budget
			// starts.
			input := fixture.CancelInput(t, ceremonyID(fixture))
			ctx, cancel := context.WithTimeout(t.Context(), test.budget)
			defer cancel()
			requestDeadline, _ := ctx.Deadline()
			if _, err := fixture.Sessions.Cancel(ctx, fixture.Actor, input); err != nil {
				t.Fatalf("Cancel: %v", err)
			}
			if time.Now().After(requestDeadline) {
				t.Fatal("Cancel committed after the request deadline")
			}
			mu.Lock()
			got := slices.Clone(deadlines)
			mu.Unlock()
			if len(got) != test.passes {
				t.Fatalf("passes = %d, want %d", len(got), test.passes)
			}
			for _, deadline := range got {
				if want := requestDeadline.Add(-reserve); !deadline.Equal(want) {
					t.Fatalf("pass deadline = %v, want the request deadline less %v (%v)", deadline, reserve, want)
				}
			}
			if got := fixture.Lifecycle(t, ceremonyID(fixture)); got != "Canceled" {
				t.Fatalf("Ceremony lifecycle = %s, want Canceled", got)
			}
			if publication := fixture.Publication(t, 0); publication.Revision != 0 {
				t.Fatalf("publication = %+v, want none", publication)
			}
			requireLossCount(t, observed, true, 1)
		})
	}
}

// TestCancelPassDeadlineAtTheReserveBoundary checks the pass deadline of a
// Cancel with a controlled clock. A pass starts when the reserve of 3 s and
// one minimum pass of 1 s remain, and not 1 ns earlier.
func TestCancelPassDeadlineAtTheReserveBoundary(t *testing.T) {
	request := results.SettleRequest{Final: true, Reserve: 3 * time.Second, MinimumPass: time.Second}
	deadline := prizegivingtest.Start.Add(time.Minute)
	for name, test := range map[string]struct {
		remaining time.Duration
		limited   bool
		want      time.Time
		pass      bool
	}{
		"5 s left":            {remaining: 5 * time.Second, limited: true, want: deadline.Add(-3 * time.Second), pass: true},
		"exactly 4 s left":    {remaining: 4 * time.Second, limited: true, want: deadline.Add(-3 * time.Second), pass: true},
		"1 ns under 4 s":      {remaining: 4*time.Second - time.Nanosecond, limited: true},
		"3.5 s left":          {remaining: 3500 * time.Millisecond, limited: true},
		"no request deadline": {pass: true},
	} {
		t.Run(name, func(t *testing.T) {
			got, pass := results.PassDeadline(request, deadline, test.limited, deadline.Add(-test.remaining))
			if pass != test.pass || !got.Equal(test.want) {
				t.Fatalf("pass deadline = %v, %t, want %v, %t", got, pass, test.want, test.pass)
			}
		})
	}
}

func TestCancelContinuesAfterARenderFailureAndAfterThreePasses(t *testing.T) {
	schedules := map[string]func(t *testing.T){
		"render failure": failPasses,
		"three passes": func(t *testing.T) {
			t.Helper()
			alwaysDue(t)
		},
	}
	for name, schedule := range schedules {
		t.Run(name, func(t *testing.T) {
			fixture := prizegivingtest.Open(t, prizegivingtest.Options{})
			fixture.TakeAndReveal(t, 0)
			fixture.Clock.Add(revealDuration)
			schedule(t)
			replay := fixture.ResultAction(t, 0, programcontrol.ResultReplayReveal)
			if _, err := fixture.Program.ActOnResult(t.Context(), fixture.Actor, replay); !errors.Is(err, results.ErrTimedRevealSettlement) {
				t.Fatalf("Result action = %v, want %v", err, results.ErrTimedRevealSettlement)
			}
			if _, err := fixture.Sessions.End(t.Context(), fixture.Actor, fixture.EndInput(t, ceremonyID(fixture))); !errors.Is(err, sessioncontrol.ErrTimedRevealSettlement) {
				t.Fatalf("End = %v, want %v", err, sessioncontrol.ErrTimedRevealSettlement)
			}
			if _, err := fixture.Sessions.Cancel(t.Context(), fixture.Actor, fixture.CancelInput(t, ceremonyID(fixture))); err != nil {
				t.Fatalf("Cancel: %v", err)
			}
			if got := fixture.Lifecycle(t, ceremonyID(fixture)); got != "Canceled" {
				t.Fatalf("Ceremony lifecycle = %s, want Canceled", got)
			}
		})
	}
}

func TestCancelLossComesFromItsOwnTransaction(t *testing.T) {
	t.Run("the third pass publishes", func(t *testing.T) {
		fixture := prizegivingtest.Open(t, prizegivingtest.Options{})
		observed := observeTelemetry(t, fixture)
		fixture.TakeAndReveal(t, 0)
		fixture.Clock.Add(revealDuration)
		var calls atomic.Int64
		results.SetPassSeams(t, nil, nil, func(
			ctx context.Context,
			plan command.Plan[results.Publication],
		) (results.Publication, error) {
			if calls.Add(1) < 3 {
				return results.Publication{}, nil
			}
			return results.ExecutePass(ctx, plan)
		}, nil)
		if _, err := fixture.Sessions.Cancel(t.Context(), fixture.Actor, fixture.CancelInput(t, ceremonyID(fixture))); err != nil {
			t.Fatalf("Cancel: %v", err)
		}
		if calls.Load() != 3 || fixture.HostReceipts(t) != 1 {
			t.Fatalf("passes = %d, host receipts = %d, want 3 and 1", calls.Load(), fixture.HostReceipts(t))
		}
		requireNoLoss(t, observed)
	})
	t.Run("another publisher publishes after a failed pass", func(t *testing.T) {
		fixture := prizegivingtest.Open(t, prizegivingtest.Options{})
		observed := observeTelemetry(t, fixture)
		fixture.TakeAndReveal(t, 0)
		fixture.Clock.Add(revealDuration)
		results.SetPassSeams(t, nil, nil, func(
			ctx context.Context,
			plan command.Plan[results.Publication],
		) (results.Publication, error) {
			if _, err := results.ExecutePass(ctx, plan); err != nil {
				t.Errorf("publish as the reconciler: %v", err)
			}
			return results.Publication{}, errors.New("render failure")
		}, nil)
		if _, err := fixture.Sessions.Cancel(t.Context(), fixture.Actor, fixture.CancelInput(t, ceremonyID(fixture))); err != nil {
			t.Fatalf("Cancel: %v", err)
		}
		if got := fixture.Lifecycle(t, ceremonyID(fixture)); got != "Canceled" {
			t.Fatalf("Ceremony lifecycle = %s, want Canceled", got)
		}
		requireNoLoss(t, observed)
	})
	t.Run("a second item completes before the final attempt", func(t *testing.T) {
		fixture := prizegivingtest.Open(t, prizegivingtest.Options{})
		observed := observeTelemetry(t, fixture)
		fixture.TakeAndReveal(t, 0)
		fixture.Clock.Add(revealDuration)
		var calls atomic.Int64
		results.SetPassSeams(t, nil, nil, func(
			ctx context.Context,
			plan command.Plan[results.Publication],
		) (results.Publication, error) {
			if calls.Add(1) > 1 {
				return results.ExecutePass(ctx, plan)
			}
			if _, err := results.ExecutePass(ctx, plan); err != nil {
				t.Errorf("publish A: %v", err)
			}
			// Another operator reveals B, and B completes. Then this pass
			// fails.
			fixture.TakeItem(t, 0, 1)                      //nolint:contextcheck // Another operator acts in its own request.
			fixture.Act(t, 0, programcontrol.ResultReveal) //nolint:contextcheck // Another operator acts in its own request.
			fixture.Clock.Add(revealDuration)
			return results.Publication{}, errors.New("render failure")
		}, nil)
		if _, err := fixture.Sessions.Cancel(t.Context(), fixture.Actor, fixture.CancelInput(t, ceremonyID(fixture))); err != nil {
			t.Fatalf("Cancel: %v", err)
		}
		requireLossCount(t, observed, true, 1)
		b := fixture.Ceremonies[0].Competitions[1]
		requireLog(t, observed, lossLog, `"identities":["CompetitionResults/`+strconv.Itoa(b)+`/"]`)
	})
}

func TestCancelLossNeedsAnAppliedCancel(t *testing.T) {
	open := func(t *testing.T) (*prizegivingtest.Fixture, *observedTelemetry) {
		t.Helper()
		fixture := prizegivingtest.Open(t, prizegivingtest.Options{})
		observed := observeTelemetry(t, fixture)
		fixture.TakeAndReveal(t, 0)
		fixture.Clock.Add(revealDuration)
		return fixture, observed
	}
	t.Run("stale", func(t *testing.T) {
		fixture, observed := open(t)
		input := fixture.CancelInput(t, ceremonyID(fixture))
		input.ExpectedLiveStateRevision--
		if _, err := fixture.Sessions.Cancel(t.Context(), fixture.Actor, input); !errors.Is(err, sessioncontrol.ErrLiveStateRevisionConflict) {
			t.Fatalf("stale Cancel = %v", err)
		}
		requireNoLoss(t, observed)
	})
	t.Run("stale in the final attempt", func(t *testing.T) {
		fixture, observed := open(t)
		failPasses(t)
		input := fixture.CancelInput(t, ceremonyID(fixture))
		input.ExpectedLiveStateRevision--
		if _, err := fixture.Sessions.Cancel(t.Context(), fixture.Actor, input); !errors.Is(err, sessioncontrol.ErrLiveStateRevisionConflict) {
			t.Fatalf("stale Cancel = %v", err)
		}
		requireNoLoss(t, observed)
	})
	t.Run("unconfirmed", func(t *testing.T) {
		fixture, observed := open(t)
		checks := alwaysDue(t)
		input := fixture.CancelInput(t, ceremonyID(fixture))
		input.Confirmed = false
		if _, err := fixture.Sessions.Cancel(t.Context(), fixture.Actor, input); !errors.Is(err, sessioncontrol.ErrCancelConfirmation) {
			t.Fatalf("unconfirmed Cancel = %v", err)
		}
		if checks.Load() != 0 {
			t.Fatalf("checks = %d, want 0", checks.Load())
		}
		requireNoLoss(t, observed)
	})
	t.Run("replay", func(t *testing.T) {
		fixture, observed := open(t)
		failPasses(t)
		input := fixture.CancelInput(t, ceremonyID(fixture))
		if _, err := fixture.Sessions.Cancel(t.Context(), fixture.Actor, input); err != nil {
			t.Fatalf("Cancel: %v", err)
		}
		requireLossCount(t, observed, true, 1)
		if _, err := fixture.Sessions.Cancel(t.Context(), fixture.Actor, input); err != nil {
			t.Fatalf("replay of the Cancel: %v", err)
		}
		requireLossCount(t, observed, true, 1)
	})
	inspectionFailure := errors.New("coverage load failed")
	t.Run("inspection fails while the caller is live", func(t *testing.T) {
		fixture, observed := open(t)
		passes := countPasses(t)
		results.SetTimedRevealsDueFault(t, func() ([]results.ResultItemRef, error) {
			return nil, inspectionFailure
		})
		if _, err := fixture.Sessions.Cancel(t.Context(), fixture.Actor, fixture.CancelInput(t, ceremonyID(fixture))); err != nil {
			t.Fatalf("Cancel: %v", err)
		}
		if passes.Load() != 0 {
			t.Fatalf("passes = %d, want 0", passes.Load())
		}
		requireLossCount(t, observed, false, 1)
		requireLossCount(t, observed, true, 0)
		if got := observed.sum(t, settlementCounter, attribute.String("outcome", "inspection_error")); got != 1 {
			t.Fatalf("inspection_error settlements = %d, want 1", got)
		}
		if got := fixture.Lifecycle(t, ceremonyID(fixture)); got != "Canceled" {
			t.Fatalf("Ceremony lifecycle = %s, want Canceled", got)
		}
	})
	t.Run("caller ends during the inspection", func(t *testing.T) {
		fixture, observed := open(t)
		passes := countPasses(t)
		// The cause tells the loop's own context check from a refusal
		// of an ended context in a later attempt.
		callerGone := errors.New("the caller went away")
		ctx, cancel := context.WithCancelCause(t.Context())
		var checks atomic.Int64
		results.SetTimedRevealsDueFault(t, func() ([]results.ResultItemRef, error) {
			checks.Add(1)
			cancel(callerGone)
			return nil, inspectionFailure
		})
		input := fixture.CancelInput(t, ceremonyID(fixture))
		if _, err := fixture.Sessions.Cancel(ctx, fixture.Actor, input); !errors.Is(err, callerGone) {
			t.Fatalf("Cancel = %v, want the cause %v", err, callerGone)
		}
		if checks.Load() != 1 || passes.Load() != 0 {
			t.Fatalf("checks = %d, passes = %d, want 1 and 0", checks.Load(), passes.Load())
		}
		if got := fixture.Lifecycle(t, ceremonyID(fixture)); got != "Live" || receiptsOf(t, fixture, input.CommandID) != 0 {
			t.Fatalf("Ceremony lifecycle = %s with a receipt, want Live with none", got)
		}
		requireNoLoss(t, observed)
	})
	t.Run("inspection fails in End and a Result action", func(t *testing.T) {
		fixture, _ := open(t)
		passes := countPasses(t)
		results.SetTimedRevealsDueFault(t, func() ([]results.ResultItemRef, error) {
			return nil, inspectionFailure
		})
		end := fixture.EndInput(t, ceremonyID(fixture))
		if _, err := fixture.Sessions.End(t.Context(), fixture.Actor, end); !errors.Is(err, inspectionFailure) || command.Recorded(err) {
			t.Fatalf("End = %v, want the unrecorded inspection error", err)
		}
		replay := fixture.ResultAction(t, 0, programcontrol.ResultReplayReveal)
		if _, err := fixture.Program.ActOnResult(t.Context(), fixture.Actor, replay); !errors.Is(err, inspectionFailure) || command.Recorded(err) {
			t.Fatalf("Result action = %v, want the unrecorded inspection error", err)
		}
		if passes.Load() != 0 || receiptsOf(t, fixture, end.CommandID) != 0 || receiptsOf(t, fixture, replay.CommandID) != 0 {
			t.Fatalf("passes = %d with receipts, want none", passes.Load())
		}
	})
	t.Run("store failure in the Cancel write", func(t *testing.T) {
		fixture, observed := open(t)
		var checks atomic.Int64
		results.SetTimedRevealsDueFault(t, func() ([]results.ResultItemRef, error) {
			checks.Add(1)
			return nil, nil
		})
		fixture.Exec(t, `CREATE TRIGGER fail_cancel BEFORE UPDATE OF lifecycle ON sessions
			WHEN NEW.lifecycle = 'Canceled' BEGIN SELECT RAISE(ABORT, 'injected'); END`)
		_, err := fixture.Sessions.Cancel(t.Context(), fixture.Actor, fixture.CancelInput(t, ceremonyID(fixture)))
		if err == nil || command.Recorded(err) {
			t.Fatalf("Cancel = %v, want the unrecorded store failure", err)
		}
		if checks.Load() != 1 {
			t.Fatalf("checks = %d, want 1", checks.Load())
		}
		requireNoLoss(t, observed)
	})
}

// TestSessionIdentityIsBuiltOnce moves the clock in the host pass of an
// End. The receipt of the End keeps the arrival time of its first attempt.
func TestSessionIdentityIsBuiltOnce(t *testing.T) {
	fixture := prizegivingtest.Open(t, prizegivingtest.Options{})
	resolveB(t, fixture)
	revealAUntilDue(t, fixture)
	arrival := fixture.Clock.Now()
	results.SetPassSeams(t, nil, nil, func(
		ctx context.Context,
		plan command.Plan[results.Publication],
	) (results.Publication, error) {
		fixture.Clock.Add(time.Second)
		return results.ExecutePass(ctx, plan)
	}, nil)
	end := fixture.EndInput(t, ceremonyID(fixture))
	if _, err := fixture.Sessions.End(t.Context(), fixture.Actor, end); err != nil {
		t.Fatalf("End: %v", err)
	}
	if got := receiptsOf(t, fixture, end.CommandID); got != 1 {
		t.Fatalf("End receipts = %d, want 1", got)
	}
	if got := fixture.ReceiptTime(t, end.CommandID); !got.Equal(arrival) {
		t.Fatalf("End receipt time = %v, want the arrival %v", got, arrival)
	}
}
