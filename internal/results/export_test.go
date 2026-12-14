package results

import (
	"context"
	"testing"
	"time"

	"github.com/dotwaffle/beamers/internal/command"
)

// SetPassSeams replaces the test seams of the host pass until the test ends.
// A nil argument keeps the seam. A test that calls it must not run in
// parallel.
func SetPassSeams(
	t *testing.T,
	before func(),
	after func(context.Context, func()) func() bool,
	execute func(context.Context, command.Plan[Publication]) (Publication, error),
	commandID func() string,
) {
	t.Helper()
	previousBefore, previousAfter := beforeExecute, afterFunc
	previousExecute, previousCommandID := executePass, newCommandID
	t.Cleanup(func() {
		beforeExecute, afterFunc = previousBefore, previousAfter
		executePass, newCommandID = previousExecute, previousCommandID
	})
	if before != nil {
		beforeExecute = before
	}
	if after != nil {
		afterFunc = after
	}
	if execute != nil {
		executePass = execute
	}
	if commandID != nil {
		newCommandID = commandID
	}
}

// ExecutePass is the default command runner of the host pass.
var ExecutePass = command.Execute[Publication]

// SetTimedRevealsDueFault makes TimedRevealsDue return the result of fault
// until the test ends. A test that calls it must not run in parallel.
func SetTimedRevealsDueFault(t *testing.T, fault func() ([]ResultItemRef, error)) {
	t.Helper()
	previous := timedRevealsDueFault
	t.Cleanup(func() { timedRevealsDueFault = previous })
	timedRevealsDueFault = fault
}

// PassDeadline returns the deadline of the next host pass of request at
// now, for a request deadline of deadline when limited is true.
func PassDeadline(request SettleRequest, deadline time.Time, limited bool, now time.Time) (time.Time, bool) {
	return request.passDeadline(deadline, limited, now)
}
