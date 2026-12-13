package programcontrol

import (
	"testing"
	"time"

	"github.com/dotwaffle/beamers/internal/results"
	"github.com/dotwaffle/beamers/internal/store"
)

// ControlCount returns how many Program Channels hold ownership state.
func ControlCount(service *Service) int {
	service.mu.Lock()
	defer service.mu.Unlock()
	return len(service.controls)
}

// SetReconcilerSeams replaces the test seams of the timed Reveal reconciler
// until the test ends. A nil hook keeps the seam, and a zero timeout keeps
// the pass timeout. A test that calls it must not run in parallel.
func SetReconcilerSeams(
	t *testing.T,
	scan func(*store.TimedRevealScan),
	pass func(sessionID int) (results.TimedRevealOutcome, error),
	timeout time.Duration,
) {
	t.Helper()
	previousScan, previousPass, previousTimeout := scanHook, passHook, passTimeout
	t.Cleanup(func() { scanHook, passHook, passTimeout = previousScan, previousPass, previousTimeout })
	if scan != nil {
		scanHook = scan
	}
	if pass != nil {
		passHook = pass
	}
	if timeout != 0 {
		passTimeout = timeout
	}
}

// WakeTimedReveals asks the reconciler of service for a scan.
func WakeTimedReveals(service *Service) {
	service.wakeTimedReveals()
}

// DrainTimedRevealWake removes a pending wake of service.
func DrainTimedRevealWake(service *Service) {
	select {
	case <-service.timedRevealWake:
	default:
	}
}
