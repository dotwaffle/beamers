package scheduledbackup

import (
	"context"
	"crypto/rand"
	"errors"
	"io"
	"log/slog"
	"math"
	"slices"
	"sync"
	"time"

	"github.com/dotwaffle/beamers/internal/backup"
	"github.com/dotwaffle/beamers/internal/diskspace"
	"github.com/dotwaffle/beamers/internal/store"
)

// blockBytes is the block of destination writes before which the run checks
// the free space.
const blockBytes uint64 = 64 << 20

// Hooks are the seams of the scheduler. Each zero field has the production
// behavior.
type Hooks struct {
	// Point is called at each named point of a run. A test pauses the run
	// there, or fails it with an error.
	Point func(ctx context.Context, point string) error
	// SnapshotOpened is called after the read-only snapshot handle opens
	// and before the snapshot starts.
	SnapshotOpened func(ctx context.Context, source *store.SnapshotSource) error
	// OpenDestination opens the Backup directory as a handle.
	OpenDestination func(path string) (Destination, error)
	// DataFree measures the free space of the data filesystem.
	DataFree func(path string) (uint64, error)
	// Random is the source of new owners.
	Random io.Reader
	// ReserveBytes and BlockBytes replace the reserve of the live database
	// and the block of destination writes.
	ReserveBytes uint64
	BlockBytes   uint64
}

func (hooks Hooks) withDefaults() Hooks {
	if hooks.OpenDestination == nil {
		hooks.OpenDestination = OpenDestination
	}
	if hooks.DataFree == nil {
		hooks.DataFree = func(path string) (uint64, error) {
			usage, err := diskspace.Stat(path)
			return usage.FreeBytes, err
		}
	}
	if hooks.Random == nil {
		hooks.Random = rand.Reader
	}
	if hooks.ReserveBytes == 0 {
		hooks.ReserveBytes = diskspace.ReserveBytes
	}
	if hooks.BlockBytes == 0 {
		hooks.BlockBytes = blockBytes
	}
	return hooks
}

func (hooks Hooks) space() spaceRules {
	return spaceRules{reserve: hooks.ReserveBytes, block: hooks.BlockBytes}
}

// Input is what New needs.
type Input struct {
	// Target is the validated Backup directory and installation. The
	// interval is not checked again here.
	Target Target
	Gate   Gate
	// Exclusion keeps runs apart from browser staging. It can be nil.
	Exclusion *Exclusion
	// Configuration is the service configuration that each Manifest holds.
	Configuration backup.Configuration
	Clock         Clock
	Logger        *slog.Logger
	Hooks         Hooks
}

// Scheduler runs the scheduled Backup at each deadline. It runs one run at
// a time. It is not part of the request drain of the service: the
// application starts it and stops it.
type Scheduler struct {
	target        Target
	gate          Gate
	exclusion     *Exclusion
	configuration backup.Configuration
	clock         Clock
	logger        *slog.Logger
	hooks         Hooks

	mu sync.Mutex
	// started is set by Start, and by a Stop before Start. stopped is set
	// by the first Stop. stop cancels the loop and each run. It is nil when
	// Start never ran.
	started bool
	stopped bool
	stop    context.CancelFunc
	// joined is closed when the loop and the last worker have ended.
	joined    chan struct{}
	abandoned bool
	// worker is the done channel of the active worker, or nil.
	worker        chan struct{}
	workerRunDone <-chan struct{}
	workerStarted time.Time
	status        status
}

// status is the mutable state behind Status.
type status struct {
	startedAt        time.Time
	fatal            error
	lastAttempt      *Attempt
	skipped          uint64
	notRun           uint64
	authorityOmitted string
	state            record
	stateKnown       bool
	pruneFailures    []string
	changed          []string
}

// New makes a scheduler. Start starts it.
func New(input Input) (*Scheduler, error) {
	if input.Gate == nil || input.Target.Dir == "" || input.Target.Interval <= 0 {
		return nil, errors.New("the scheduled Backup needs a gate, a directory and an interval")
	}
	if input.Clock == nil {
		input.Clock = SystemClock()
	}
	if input.Logger == nil {
		input.Logger = slog.New(slog.DiscardHandler)
	}
	return &Scheduler{
		target:        input.Target,
		gate:          input.Gate,
		exclusion:     input.Exclusion,
		configuration: input.Configuration,
		clock:         input.Clock,
		logger:        input.Logger,
		hooks:         input.Hooks.withDefaults(),
		joined:        make(chan struct{}),
	}, nil
}

// Start starts the scheduler. The first deadline is one interval after the
// start. It first runs the cleanup of leftover staging and reconcile. A
// second Start does nothing, also after Stop.
func (scheduler *Scheduler) Start() {
	if scheduler == nil {
		return
	}
	scheduler.mu.Lock()
	defer scheduler.mu.Unlock()
	if scheduler.started {
		return
	}
	scheduler.started = true
	ctx, stop := context.WithCancel(context.Background())
	scheduler.stop = stop
	scheduler.status.startedAt = scheduler.clock.Now()
	scheduler.startWorkerLocked(ctx, false)
	go scheduler.loop(ctx)
}

// Stop cancels the loop and the active run. Wait waits for them. Stop is
// safe before Start and safe to call more than once.
func (scheduler *Scheduler) Stop() {
	if scheduler == nil {
		return
	}
	scheduler.mu.Lock()
	defer scheduler.mu.Unlock()
	if scheduler.stopped {
		return
	}
	scheduler.stopped = true
	if !scheduler.started {
		// A scheduler that never started has nothing to join. A later
		// Start does nothing.
		scheduler.started = true
		close(scheduler.joined)
		return
	}
	scheduler.stop()
}

// Wait waits until the loop and the active run have ended, or until ctx is
// done. A Wait that ctx ended leaves the run behind: later calls return at
// once. The caller calls Stop first.
func (scheduler *Scheduler) Wait(ctx context.Context) error {
	if scheduler == nil {
		return nil
	}
	scheduler.mu.Lock()
	joined, abandoned := scheduler.joined, scheduler.abandoned
	scheduler.mu.Unlock()
	if abandoned {
		select {
		case <-joined:
			return nil
		default:
			return errRunLeftBehind
		}
	}
	select {
	case <-joined:
		return nil
	case <-ctx.Done():
		scheduler.mu.Lock()
		scheduler.abandoned = true
		scheduler.mu.Unlock()
		return errors.Join(errRunLeftBehind, context.Cause(ctx))
	}
}

var errRunLeftBehind = errors.New("the scheduled Backup did not stop within the shutdown budget")

func (scheduler *Scheduler) loop(ctx context.Context) {
	defer func() {
		scheduler.mu.Lock()
		worker := scheduler.worker
		scheduler.mu.Unlock()
		if worker != nil {
			<-worker
		}
		close(scheduler.joined)
	}()
	interval := scheduler.target.Interval
	next := scheduler.clock.Now().Add(interval)
	for {
		timer := scheduler.clock.NewTimer(next.Sub(scheduler.clock.Now()))
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C():
		}
		scheduler.deadline(ctx)
		now := scheduler.clock.Now()
		for !next.After(now) {
			next = next.Add(interval)
		}
	}
}

// deadline starts a run, or counts a skipped run when a run is active.
func (scheduler *Scheduler) deadline(ctx context.Context) {
	scheduler.mu.Lock()
	defer scheduler.mu.Unlock()
	if scheduler.status.fatal != nil || ctx.Err() != nil {
		return
	}
	if scheduler.worker != nil {
		scheduler.status.skipped++
		scheduler.logger.Warn(
			"scheduled Backup skipped: the earlier run is still active",
			slog.String("component", "backup"),
			slog.Uint64("skipped", scheduler.status.skipped),
			slog.Bool("earlier_run_canceled", scheduler.workerCanceledLocked()),
		)
		return
	}
	scheduler.startWorkerLocked(ctx, true)
}

// workerCanceledLocked reports whether the active run is canceled but has
// not ended: it is blocked, for example on the Backup directory.
func (scheduler *Scheduler) workerCanceledLocked() bool {
	if scheduler.worker == nil {
		return false
	}
	select {
	case <-scheduler.workerRunDone:
		return true
	default:
		return false
	}
}

func (scheduler *Scheduler) startWorkerLocked(ctx context.Context, snapshot bool) {
	done := make(chan struct{})
	runContext, cancel := context.WithCancelCause(ctx)
	scheduler.worker = done
	scheduler.workerRunDone = runContext.Done()
	scheduler.workerStarted = scheduler.clock.Now()
	go func() {
		defer close(done)
		defer cancel(nil)
		scheduler.runOnce(runContext, cancel, snapshot)
		scheduler.mu.Lock()
		scheduler.worker = nil
		scheduler.workerRunDone = nil
		scheduler.mu.Unlock()
		if scheduler.hooks.Point != nil {
			_ = scheduler.hooks.Point(context.WithoutCancel(runContext), PointRunEnd)
		}
	}()
}

// runOnce admits one run and executes it. A run with snapshot false is the
// cleanup and reconcile at start.
func (scheduler *Scheduler) runOnce(ctx context.Context, cancel context.CancelCauseFunc, snapshot bool) {
	started := scheduler.clock.Now()
	excluded, err := scheduler.exclusion.admit(cancel)
	if err != nil {
		scheduler.finishRun(ctx, runOutcome{started: started, snapshot: snapshot, admitted: false, err: err})
		return
	}
	defer excluded()
	token, err := scheduler.gate.Admit(cancel)
	if err != nil {
		scheduler.finishRun(ctx, runOutcome{started: started, snapshot: snapshot, admitted: false, err: err})
		return
	}
	defer token.Release()
	current := &run{scheduler: scheduler, token: token}
	err = current.execute(ctx, snapshot)
	if err != nil {
		current.cleanup(ctx)
	}
	if current.destination != nil {
		if closeErr := current.destination.Close(); closeErr != nil && err == nil {
			err = classed(ClassDestination, closeErr)
		}
	}
	outcome := runOutcome{started: started, snapshot: snapshot, admitted: true, err: err, name: current.published}
	if err == nil && current.prepared != nil {
		outcome.authorityOmitted = current.prepared.Report().AuthorityOmitted
	}
	scheduler.finishRun(ctx, outcome)
}

type runOutcome struct {
	started          time.Time
	snapshot         bool
	admitted         bool
	err              error
	name             string
	authorityOmitted string
}

// finishRun records and logs the outcome of a run.
func (scheduler *Scheduler) finishRun(ctx context.Context, outcome runOutcome) {
	class := ""
	if outcome.err != nil {
		class = classOf(ctx, outcome.err)
	}
	scheduler.mu.Lock()
	defer scheduler.mu.Unlock()
	if errors.Is(outcome.err, ErrOwnerFile) {
		scheduler.status.fatal = outcome.err
	}
	if !outcome.snapshot {
		if outcome.err != nil {
			scheduler.logger.Warn(
				"scheduled Backup start cleanup did not complete",
				slog.String("component", "backup"),
				slog.String("reason_class", class),
				slog.String("error", outcome.err.Error()),
			)
		}
		return
	}
	attempt := &Attempt{At: outcome.started, Result: ResultSucceeded}
	switch {
	case outcome.err == nil:
		scheduler.status.authorityOmitted = outcome.authorityOmitted
		scheduler.logger.Info(
			"scheduled Backup published",
			slog.String("component", "backup"),
			slog.String("archive", outcome.name),
			slog.Duration("duration", scheduler.clock.Now().Sub(outcome.started)),
		)
		if outcome.authorityOmitted != "" {
			scheduler.logger.Warn(
				"scheduled Backup holds no local certificate authority",
				slog.String("component", "backup"),
				slog.String("reason", outcome.authorityOmitted),
			)
		}
	case !outcome.admitted:
		scheduler.status.notRun++
		attempt.Result, attempt.ReasonClass, attempt.Reason = ResultNotRun, class, outcome.err.Error()
		scheduler.logger.Warn(
			"scheduled Backup did not run",
			slog.String("component", "backup"),
			slog.String("reason_class", class),
			slog.String("error", outcome.err.Error()),
		)
	default:
		attempt.Result, attempt.ReasonClass, attempt.Reason = ResultFailed, class, outcome.err.Error()
		scheduler.logger.Error(
			"scheduled Backup failed",
			slog.String("component", "backup"),
			slog.String("reason_class", class),
			slog.String("error", outcome.err.Error()),
		)
	}
	scheduler.status.lastAttempt = attempt
}

// observeState records the state that a run read or wrote.
func (scheduler *Scheduler) observeState(state record) {
	scheduler.mu.Lock()
	defer scheduler.mu.Unlock()
	scheduler.status.state = state
	scheduler.status.stateKnown = true
}

// observeChanged records the confirmed names whose file changed in the last
// run.
func (scheduler *Scheduler) observeChanged(names []string) {
	scheduler.mu.Lock()
	defer scheduler.mu.Unlock()
	scheduler.status.changed = slices.Clone(names)
}

func (scheduler *Scheduler) observePrune(failures []string) {
	scheduler.mu.Lock()
	defer scheduler.mu.Unlock()
	scheduler.status.pruneFailures = failures
}

func (scheduler *Scheduler) point(ctx context.Context, name string) error {
	if scheduler.hooks.Point == nil {
		return nil
	}
	return scheduler.hooks.Point(ctx, name)
}

func (scheduler *Scheduler) mode() backup.Mode {
	if scheduler.target.Sanitized {
		return backup.Sanitized
	}
	return backup.FullFidelity
}

func (scheduler *Scheduler) measure(target Target) (spaceEstimate, error) {
	return measureInstallation(target, scheduler.hooks.DataFree)
}

func (scheduler *Scheduler) snapshot(ctx context.Context, dataDir, destination string) error {
	return snapshotDatabase(ctx, snapshotInput{
		dataDir: dataDir, destination: destination, opened: scheduler.hooks.SnapshotOpened,
	})
}

// Results of an attempt.
const (
	ResultSucceeded = "succeeded"
	ResultFailed    = "failed"
	ResultNotRun    = "not_run"
)

// Attempt is the last attempt of a scheduled Backup.
type Attempt struct {
	At          time.Time `json:"at"`
	Result      string    `json:"result"`
	ReasonClass string    `json:"reason_class,omitempty"`
	Reason      string    `json:"reason,omitempty"`
}

// Confirmed is the last confirmed scheduled Backup.
type Confirmed struct {
	Name        string    `json:"name"`
	SnapshotAt  time.Time `json:"snapshot_at"`
	AgeSeconds  float64   `json:"age_seconds"`
	PublishedAt time.Time `json:"published_at,omitzero"`
}

// Status is the state of the scheduled Backup that diagnostics report.
type Status struct {
	Enabled         bool        `json:"enabled"`
	IntervalSeconds float64     `json:"interval_seconds"`
	Mode            backup.Mode `json:"mode"`
	KeepLast        int         `json:"keep_last"`
	KeepDays        int         `json:"keep_days"`
	// Stopped is the error that stopped the scheduler, such as a damaged
	// owner file.
	Stopped      string     `json:"stopped,omitempty"`
	RunningSince *time.Time `json:"running_since,omitempty"`
	// EarlierRunBlocked means a canceled run has not ended, for example
	// because a call on the Backup directory has not returned. No run
	// starts until it ends.
	EarlierRunBlocked bool       `json:"earlier_run_blocked"`
	LastAttempt       *Attempt   `json:"last_attempt,omitempty"`
	LastConfirmed     *Confirmed `json:"last_confirmed,omitempty"`
	Skipped           uint64     `json:"skipped"`
	NotRun            uint64     `json:"not_run"`
	Overdue           bool       `json:"overdue"`
	AuthorityOmitted  string     `json:"authority_omitted,omitempty"`
	ProtectedArchive  string     `json:"protected_archive,omitempty"`
	// Unconfirmed are published names that reconcile did not confirm.
	// Beamers keeps them. An operator can inspect or delete them.
	Unconfirmed   []string `json:"unconfirmed"`
	ClockError    string   `json:"clock_error,omitempty"`
	PruneFailures []string `json:"prune_failures,omitempty"`
	// Changed are confirmed names whose file was not the archive that a
	// run verified when this run checked it. This run does not delete
	// them. A later run checks each name again as an unconfirmed name, and
	// a valid archive with the right stamp is confirmed and can be pruned.
	Changed []string `json:"changed,omitempty"`
}

// Status returns the state of the scheduled Backup now.
func (scheduler *Scheduler) Status() Status {
	if scheduler == nil {
		return Status{Unconfirmed: []string{}}
	}
	now := scheduler.clock.Now()
	scheduler.mu.Lock()
	defer scheduler.mu.Unlock()
	interval := scheduler.target.Interval
	found := Status{
		Enabled:           true,
		IntervalSeconds:   interval.Seconds(),
		Mode:              scheduler.mode(),
		KeepLast:          scheduler.target.KeepLast,
		KeepDays:          scheduler.target.KeepDays,
		EarlierRunBlocked: scheduler.workerCanceledLocked(),
		LastAttempt:       scheduler.status.lastAttempt,
		Skipped:           scheduler.status.skipped,
		NotRun:            scheduler.status.notRun,
		AuthorityOmitted:  scheduler.status.authorityOmitted,
		ProtectedArchive:  scheduler.status.state.Protected,
		Unconfirmed:       slices.Clone(scheduler.status.state.Unresolved),
		PruneFailures:     slices.Clone(scheduler.status.pruneFailures),
		Changed:           slices.Clone(scheduler.status.changed),
	}
	if found.Unconfirmed == nil {
		found.Unconfirmed = []string{}
	}
	if scheduler.status.fatal != nil {
		found.Stopped = scheduler.status.fatal.Error()
	}
	if scheduler.worker != nil {
		running := scheduler.workerStarted
		found.RunningSince = &running
	}
	if newest, exists := scheduler.status.state.newestStamp(); exists && newest.Sub(now) > interval {
		found.ClockError = "an archive has a stamp more than one interval in the future: check the clock of the host"
	}
	overdueAfter := saturatingDouble(interval)
	if last := scheduler.status.state.Last; last != nil {
		found.LastConfirmed = &Confirmed{
			Name:        last.Name,
			SnapshotAt:  last.SnapshotAt,
			AgeSeconds:  now.Sub(last.SnapshotAt).Seconds(),
			PublishedAt: last.PublishedAt,
		}
		found.Overdue = now.Sub(last.SnapshotAt) > overdueAfter
	} else {
		found.Overdue = !scheduler.status.startedAt.IsZero() && now.Sub(scheduler.status.startedAt) > overdueAfter
	}
	found.Overdue = found.Overdue || found.ClockError != ""
	return found
}

func saturatingDouble(duration time.Duration) time.Duration {
	if duration > math.MaxInt64/2 {
		return math.MaxInt64
	}
	return 2 * duration
}
