package programcontrol_test

import (
	"testing"
	"time"

	"github.com/dotwaffle/beamers/internal/prizegivingtest"
)

// TestChannelReadPublishesAsTheHost guards the transitional channel read:
// it publishes an elapsed Reveal through the host pass, so the publication
// records no Account, and a second read adds nothing.
func TestChannelReadPublishesAsTheHost(t *testing.T) {
	fixture := prizegivingtest.Open(t, prizegivingtest.Options{})
	fixture.TakeAndReveal(t, 0)
	fixture.Clock.Add(3 * time.Second)
	for range 2 {
		if _, err := fixture.Program.ControlView(t.Context(), fixture.Actor, fixture.EventID, fixture.Ceremonies[0].ID); err != nil {
			t.Fatalf("read the control View: %v", err)
		}
	}
	if publication := fixture.Publication(t, 0); publication.Revision != 1 || publication.CreatedByAccountID != 0 {
		t.Fatalf("publication = revision %d, creator %d, want revision 1 with no Account", publication.Revision, publication.CreatedByAccountID)
	}
	if got := fixture.HostReceipts(t); got != 1 {
		t.Fatalf("host receipts = %d, want 1", got)
	}
	if got := fixture.Count(t, `SELECT count(*) FROM command_receipts WHERE action = 'CompleteTimedResultReveal' AND actor_kind != 'Host'`); got != 0 {
		t.Fatalf("Account receipts of the pass = %d, want 0", got)
	}
}
