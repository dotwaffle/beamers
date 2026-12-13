package programcontrol_test

import (
	"testing"
	"time"

	"github.com/dotwaffle/beamers/internal/prizegivingtest"
)

// TestControlViewCommitsNothing reads the control View after a timed
// Reveal completed, with no reconciler. The read publishes nothing and
// writes no receipt, no Audit Entry, no stage state, and no revision.
func TestControlViewCommitsNothing(t *testing.T) {
	fixture := prizegivingtest.Open(t, prizegivingtest.Options{})
	fixture.TakeAndReveal(t, 0)
	fixture.Clock.Add(3 * time.Second)
	counts := func() [4]int {
		return [4]int{
			fixture.Count(t, `SELECT count(*) FROM command_receipts`),
			fixture.Count(t, `SELECT count(*) FROM audit_entries`),
			fixture.Count(t, `SELECT count(*) FROM results_publications`),
			fixture.Count(t, `SELECT program_output_revision FROM sessions WHERE id = ?`, fixture.Ceremonies[0].ID),
		}
	}
	before, stored := counts(), fixture.StoredStates(t, 0)
	view, err := fixture.Program.ControlView(t.Context(), fixture.Actor, fixture.EventID, fixture.Ceremonies[0].ID)
	if err != nil {
		t.Fatalf("read the control View: %v", err)
	}
	if output := view.Channel.Output.Result; output == nil || output.Status != "Revealed" {
		t.Fatalf("Program Output = %+v, want Revealed", output)
	}
	if after := counts(); after != before {
		t.Fatalf("receipts, Audit Entries, publications, revision = %v, want %v", after, before)
	}
	if after := fixture.StoredStates(t, 0); len(after) != len(stored) || after[0] != stored[0] {
		t.Fatalf("stored states = %+v, want %+v", after, stored)
	}
}
