package scheduledbackup

import (
	"context"
	"errors"
	"time"
)

// ErrUnavailable means the installation does not admit a scheduled Backup
// now: it is closing, in Maintenance Mode, restoring, upgrading, or not
// started.
var ErrUnavailable = errors.New("the installation does not admit a scheduled Backup now")

// ErrRevoked means the admission of a run was revoked: a Restore, an
// upgrade or a shutdown closed the gate. The run makes no further change
// in the data directory.
var ErrRevoked = errors.New("the admission of the scheduled Backup was revoked")

// Gate admits a run on the current installation.
type Gate interface {
	// Admit returns a token for one run. The gate calls cancel when it
	// closes. A closed gate returns ErrUnavailable.
	Admit(cancel context.CancelCauseFunc) (Token, error)
}

// Token is the admission of one run. Each change in the data directory
// runs inside a gated section that Enter opens.
type Token interface {
	// Enter opens a gated section. It fails with ErrRevoked when the gate
	// closed after the admission, also when it opened again, and with the
	// error of ctx when ctx is done. leave ends the section. The gate waits
	// for an open section before it changes the installation.
	Enter(ctx context.Context) (leave func(), err error)
	// Check fails like Enter when the admission was revoked or ctx is
	// done, and opens nothing. A run calls it inside a section before each
	// change of the data directory, so a run that the gate revoked while
	// it was in a section starts no further change. A gate that did not
	// wait for the section, as a shutdown whose budget ended, can then
	// release the installation.
	Check(ctx context.Context) error
	// SchemaVersion is the schema version of the admitted installation.
	SchemaVersion() int
	// Release ends the admission.
	Release()
}

// Clock tells the time and makes timers. Tests use a fake.
type Clock interface {
	Now() time.Time
	NewTimer(duration time.Duration) Timer
}

// Timer is a timer of a Clock.
type Timer interface {
	C() <-chan time.Time
	Stop() bool
}

// SystemClock is the clock of the host.
func SystemClock() Clock {
	return systemClock{}
}

type systemClock struct{}

func (systemClock) Now() time.Time { return time.Now() }

func (systemClock) NewTimer(duration time.Duration) Timer {
	return systemTimer{timer: time.NewTimer(duration)}
}

type systemTimer struct {
	timer *time.Timer
}

func (timer systemTimer) C() <-chan time.Time { return timer.timer.C }

func (timer systemTimer) Stop() bool { return timer.timer.Stop() }
