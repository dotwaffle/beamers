package store_test

import (
	"errors"
	"testing"
	"time"

	"github.com/dotwaffle/beamers/internal/authz"
	"github.com/dotwaffle/beamers/internal/command"
	"github.com/dotwaffle/beamers/internal/prizegivingtest"
	"github.com/dotwaffle/beamers/internal/results"
	"github.com/dotwaffle/beamers/internal/store"
)

// TestHostPassActsAsHostMaintenance guards the actor of each part of a host
// pass. The domain entrypoints of the pass admit host maintenance, and the
// receipt operations run as the command replay System Actor. The test
// declares the receipt operations for command replay only.
func TestHostPassActsAsHostMaintenance(t *testing.T) {
	fixture := prizegivingtest.Open(t, prizegivingtest.Options{})
	fixture.TakeAndReveal(t, 0)
	fixture.Clock.Add(3 * time.Second)
	store.NarrowDeclarationForTest(t,
		"SQLite.BeginCommand", "CommandTx.LookupReceipt",
		"CommandTx.RecordOutcomeWithAudit", "CommandTx.CommitConflict",
	)
	outcome, err := fixture.Results.CompleteTimedReveals(t.Context(), results.CompleteTimedRevealsInput{
		EventID: fixture.EventID, SessionID: fixture.Ceremonies[0].ID,
	})
	if err != nil || outcome != results.TimedRevealPublished {
		t.Fatalf("host pass = %q, %v, want %q", outcome, err, results.TimedRevealPublished)
	}
	ids := fixture.Count(t, `SELECT count(*) FROM command_receipts WHERE action = 'CompleteTimedResultReveal'`)
	if ids != 1 {
		t.Fatalf("host receipts = %d, want 1", ids)
	}
	commandID := fixture.CommandIDOf(t, "CompleteTimedResultReveal")
	_, err = command.Execute(prizegivingtest.HostContext(t.Context()), command.Plan[results.Publication]{
		Storage: fixture.Storage,
		Identity: store.CommandIdentity{
			Actor: store.CommandActorHost, HostUser: "server", CommandID: commandID,
			PayloadHash: command.PayloadHash("conflict"), Action: "CompleteTimedResultReveal",
			TargetType: "Session", TargetID: "0", Now: fixture.Clock.Now(),
		},
		Authorization: command.Authorization{Facts: authz.Installation()},
		Replay:        func(string) (results.Publication, error) { return results.Publication{}, nil },
		Apply: func(*store.CommandTx) (command.Execution[results.Publication], error) {
			return command.Execution[results.Publication]{}, errors.New("a conflicting pass must not apply")
		},
	})
	if !errors.Is(err, store.ErrCommandConflict) || !command.Recorded(err) {
		t.Fatalf("conflicting host pass = %v, want the recorded conflict", err)
	}
}
