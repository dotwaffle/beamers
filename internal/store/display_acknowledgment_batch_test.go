package store

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/dotwaffle/beamers/internal/systemactor"
)

// testWait bounds each wait of these tests, so a broken batcher fails a test
// instead of hanging it.
const testWait = 10 * time.Second

// acknowledgmentHold names where the gate holds the first batch.
type acknowledgmentHold uint8

const (
	// holdBeforeBegin holds the first batch before it begins its
	// transaction, so later acknowledgments queue behind it.
	holdBeforeBegin acknowledgmentHold = iota
	// holdBeforeCommit holds the first batch after it recorded its
	// acknowledgments and before COMMIT.
	holdBeforeCommit
)

// acknowledgmentGate records the size of each acknowledgment batch and holds
// the first batch until the test releases it.
type acknowledgmentGate struct {
	mu          sync.Mutex
	sizes       []int
	held        bool
	started     chan struct{}
	release     chan struct{}
	releaseOnce sync.Once
}

// holdFirstAcknowledgmentBatch installs the gate. The test cleanup releases
// it, so a failed test does not leave the committer held under Close.
func holdFirstAcknowledgmentBatch(
	t *testing.T,
	installationStore *SQLite,
	hold acknowledgmentHold,
) *acknowledgmentGate {
	t.Helper()
	gate := &acknowledgmentGate{started: make(chan struct{}), release: make(chan struct{})}
	holdFirst := func() {
		gate.mu.Lock()
		first := !gate.held
		gate.held = true
		gate.mu.Unlock()
		if first {
			close(gate.started)
			<-gate.release
		}
	}
	batcher := &installationStore.acknowledgments
	batcher.mu.Lock()
	defer batcher.mu.Unlock()
	batcher.batchStarted = func(size int) {
		gate.mu.Lock()
		gate.sizes = append(gate.sizes, size)
		gate.mu.Unlock()
		if hold == holdBeforeBegin {
			holdFirst()
		}
	}
	if hold == holdBeforeCommit {
		batcher.batchApplied = func(int) { holdFirst() }
	}
	t.Cleanup(gate.open)
	return gate
}

func (gate *acknowledgmentGate) open() {
	gate.releaseOnce.Do(func() { close(gate.release) })
}

func (gate *acknowledgmentGate) waitStarted(t *testing.T) {
	t.Helper()
	select {
	case <-gate.started:
	case <-time.After(testWait):
		t.Fatal("the first acknowledgment batch did not start")
	}
}

func (gate *acknowledgmentGate) batchSizes() []int {
	gate.mu.Lock()
	defer gate.mu.Unlock()
	return slices.Clone(gate.sizes)
}

// receive returns the result of one acknowledgment, or fails the test when
// none arrives in time.
func receive(t *testing.T, result <-chan error, what string) error {
	t.Helper()
	select {
	case err := <-result:
		return err
	case <-time.After(testWait):
		t.Fatalf("no result for %s", what)
		return nil
	}
}

// requireNoResult fails the test when a result arrives while a batch is held.
func requireNoResult(t *testing.T, result <-chan error, what string) {
	t.Helper()
	select {
	case err := <-result:
		t.Fatalf("%s returned %v while its batch was held", what, err)
	case <-time.After(100 * time.Millisecond):
	}
}

func waitForBatcher(t *testing.T, installationStore *SQLite, what string, done func(*acknowledgmentBatcher) bool) {
	t.Helper()
	deadline := time.Now().Add(testWait)
	for {
		installationStore.acknowledgments.mu.Lock()
		ready := done(&installationStore.acknowledgments)
		installationStore.acknowledgments.mu.Unlock()
		if ready {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("batcher did not reach: %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

func waitForPendingAcknowledgments(t *testing.T, installationStore *SQLite, want int) {
	t.Helper()
	waitForBatcher(t, installationStore, fmt.Sprintf("%d pending", want), func(batcher *acknowledgmentBatcher) bool {
		return len(batcher.pending) == want
	})
}

// waitForIdleCommitter waits until the committer has ended, so the store
// holds every write of the batches.
func waitForIdleCommitter(t *testing.T, installationStore *SQLite) {
	t.Helper()
	waitForBatcher(t, installationStore, "idle", func(batcher *acknowledgmentBatcher) bool {
		return !batcher.running
	})
}

type acknowledgmentTestDisplay struct {
	id             int
	credentialHash string
}

func createAcknowledgmentTestDisplays(
	t *testing.T,
	installationStore *SQLite,
	count int,
) []acknowledgmentTestDisplay {
	t.Helper()
	maintenance := hostMaintenanceContext(t.Context())
	enrolledAt := time.Date(2026, time.August, 21, 9, 0, 0, 0, time.UTC)
	displays := make([]acknowledgmentTestDisplay, 0, count)
	for index := range count {
		display := installationStore.client.Display.Create().
			SetName(fmt.Sprintf("Hall %d", index)).SetEnrolledAt(enrolledAt).SaveX(maintenance)
		credentialHash := fmt.Sprintf("%064x", index+1)
		installationStore.client.DisplayCredential.Create().
			SetDisplayID(display.ID).SetTokenHash(credentialHash).SaveX(maintenance)
		displays = append(displays, acknowledgmentTestDisplay{id: display.ID, credentialHash: credentialHash})
	}
	return displays
}

func acknowledgmentAt(displayID int, position int64) DisplayAcknowledgment {
	return DisplayAcknowledgment{
		DisplayID: displayID, ProtocolVersion: "v1", AssetVersion: "asset",
		StreamID: "stream", StreamPosition: position,
		AppliedAt: time.Date(2026, time.August, 21, 9, 30, 0, 0, time.UTC),
	}
}

// storedStreamPosition reads the committed position from the reader pool,
// so it does not wait for a batch that holds the writer.
func storedStreamPosition(t *testing.T, installationStore *SQLite, displayID int) int64 {
	t.Helper()
	return installationStore.readClient().Display.GetX(hostMaintenanceContext(t.Context()), displayID).AppliedStreamPosition
}

// recordAsync records one acknowledgment at position in a new goroutine and
// returns the channel that receives its result.
func recordAsync(
	ctx context.Context,
	installationStore *SQLite,
	display acknowledgmentTestDisplay,
	position int64,
) <-chan error {
	result := make(chan error, 1)
	go func() {
		result <- installationStore.Displays().RecordDisplayFrameAcknowledgment(
			ctx, display.credentialHash, acknowledgmentAt(display.id, position), true,
		)
	}()
	return result
}

// failDisplayUpdates makes every update of one Display fail inside its
// statement with the given RAISE action, after SQLite changed the row.
func failDisplayUpdates(t *testing.T, installationStore *SQLite, displayID int, action string) {
	t.Helper()
	trigger := fmt.Sprintf(
		`CREATE TRIGGER fail_display_%d AFTER UPDATE ON displays WHEN NEW.id = %d
		BEGIN SELECT RAISE(%s, 'injected Display update failure'); END`,
		displayID, displayID, action,
	)
	if _, err := installationStore.database.ExecContext(t.Context(), trigger); err != nil {
		t.Fatalf("create failing trigger: %v", err)
	}
}

// queueBehindHeldBatch records the acknowledgment of the first Display, holds
// its batch before it begins, and queues one acknowledgment for each other
// Display, at the position of its index plus one. It returns the results of
// the queued acknowledgments.
func queueBehindHeldBatch(
	t *testing.T,
	installationStore *SQLite,
	displays []acknowledgmentTestDisplay,
) (*acknowledgmentGate, <-chan error, []<-chan error) {
	t.Helper()
	gate := holdFirstAcknowledgmentBatch(t, installationStore, holdBeforeBegin)
	ctx := systemactor.NewContext(t.Context(), systemactor.Display)
	held := recordAsync(ctx, installationStore, displays[0], 1)
	gate.waitStarted(t)
	queued := make([]<-chan error, 0, len(displays)-1)
	for index := 1; index < len(displays); index++ {
		queued = append(queued, recordAsync(ctx, installationStore, displays[index], int64(index+1)))
		// Arrival order is the order of the batch.
		waitForPendingAcknowledgments(t, installationStore, index)
	}
	return gate, held, queued
}

// TestConcurrentAcknowledgmentsShareOneCommit proves the group commit. The
// acknowledgments that arrive while a batch commits share the next writer
// transaction, and each acknowledgment that returns nil is stored.
func TestConcurrentAcknowledgmentsShareOneCommit(t *testing.T) {
	t.Parallel()
	installationStore := openEventTestInstallation(t)
	displays := createAcknowledgmentTestDisplays(t, installationStore, 12)
	gate, held, queued := queueBehindHeldBatch(t, installationStore, displays)
	gate.open()

	results := append([]<-chan error{held}, queued...)
	for index, result := range results {
		if err := receive(t, result, fmt.Sprintf("acknowledgment %d", index)); err != nil {
			t.Fatalf("record acknowledgment %d: %v", index, err)
		}
	}
	if sizes := gate.batchSizes(); !slices.Equal(sizes, []int{1, len(displays) - 1}) {
		t.Fatalf("batch sizes = %v, want [1 %d]", sizes, len(displays)-1)
	}
	for index, display := range displays {
		if position := storedStreamPosition(t, installationStore, display.id); position != int64(index+1) {
			t.Errorf("Display %d stored position %d, want %d", index, position, index+1)
		}
	}
}

// TestAcknowledgmentBatchHoldsAtMostItsLimit proves that one transaction
// commits at most 64 acknowledgments, and that the batcher records every
// queued acknowledgment. The numbers are literal, so a change of the limit
// fails the test.
func TestAcknowledgmentBatchHoldsAtMostItsLimit(t *testing.T) {
	t.Parallel()
	installationStore := openEventTestInstallation(t)
	displays := createAcknowledgmentTestDisplays(t, installationStore, 71)
	gate, held, queued := queueBehindHeldBatch(t, installationStore, displays)
	gate.open()

	results := append([]<-chan error{held}, queued...)
	for index, result := range results {
		if err := receive(t, result, fmt.Sprintf("acknowledgment %d", index)); err != nil {
			t.Fatalf("record acknowledgment %d: %v", index, err)
		}
	}
	if sizes := gate.batchSizes(); !slices.Equal(sizes, []int{1, 64, 6}) {
		t.Fatalf("batch sizes = %v, want [1 64 6]", sizes)
	}
	for index, display := range displays {
		if position := storedStreamPosition(t, installationStore, display.id); position != int64(index+1) {
			t.Errorf("Display %d stored position %d, want %d", index, position, index+1)
		}
	}
}

// TestAcknowledgmentAnswersOnlyAfterCommit proves that no acknowledgment of a
// batch gets its result before the batch committed.
func TestAcknowledgmentAnswersOnlyAfterCommit(t *testing.T) {
	t.Parallel()
	installationStore := openEventTestInstallation(t)
	displays := createAcknowledgmentTestDisplays(t, installationStore, 1)
	gate := holdFirstAcknowledgmentBatch(t, installationStore, holdBeforeCommit)
	ctx := systemactor.NewContext(t.Context(), systemactor.Display)

	result := recordAsync(ctx, installationStore, displays[0], 1)
	gate.waitStarted(t)
	requireNoResult(t, result, "an acknowledgment")
	if position := storedStreamPosition(t, installationStore, displays[0].id); position != 0 {
		t.Fatalf("readers see position %d before COMMIT", position)
	}
	gate.open()
	if err := receive(t, result, "the acknowledgment"); err != nil {
		t.Fatalf("record acknowledgment: %v", err)
	}
	if position := storedStreamPosition(t, installationStore, displays[0].id); position != 1 {
		t.Fatalf("stored position %d after the result, want 1", position)
	}
}

// TestRefusedAcknowledgmentDoesNotFailItsBatch proves that each
// acknowledgment of a batch has its own outcome. A refused acknowledgment
// stores nothing, and the other acknowledgments of its batch commit.
func TestRefusedAcknowledgmentDoesNotFailItsBatch(t *testing.T) {
	t.Parallel()
	installationStore := openEventTestInstallation(t)
	displays := createAcknowledgmentTestDisplays(t, installationStore, 6)
	ctx := systemactor.NewContext(t.Context(), systemactor.Display)
	// Display 4 has a stored frame at position 50, so position 40 regresses.
	if err := installationStore.Displays().RecordDisplayFrameAcknowledgment(
		ctx, displays[4].credentialHash, acknowledgmentAt(displays[4].id, 50), true,
	); err != nil {
		t.Fatalf("record the stored frame: %v", err)
	}
	waitForIdleCommitter(t, installationStore)
	gate := holdFirstAcknowledgmentBatch(t, installationStore, holdBeforeBegin)

	held := recordAsync(ctx, installationStore, displays[0], 1)
	gate.waitStarted(t)
	valid := []<-chan error{recordAsync(ctx, installationStore, displays[1], 2)}
	// The credential of Display 2 names a different Display.
	otherDisplay := recordAsync(ctx, installationStore,
		acknowledgmentTestDisplay{id: displays[3].id, credentialHash: displays[2].credentialHash}, 3)
	valid = append(valid, recordAsync(ctx, installationStore, displays[3], 4))
	regression := recordAsync(ctx, installationStore, displays[4], 40)
	unknown := recordAsync(ctx, installationStore,
		acknowledgmentTestDisplay{id: displays[5].id, credentialHash: fmt.Sprintf("%064x", 999)}, 6)
	valid = append(valid, recordAsync(ctx, installationStore, displays[5], 7))
	waitForPendingAcknowledgments(t, installationStore, 6)
	gate.open()

	if err := receive(t, held, "the held acknowledgment"); err != nil {
		t.Fatalf("record the held acknowledgment: %v", err)
	}
	for index, result := range valid {
		if err := receive(t, result, "a valid acknowledgment"); err != nil {
			t.Errorf("valid acknowledgment %d in the batch: %v", index, err)
		}
	}
	if err := receive(t, otherDisplay, "the other Display"); !errors.Is(err, ErrDisplayCredential) {
		t.Errorf("acknowledgment for another Display = %v, want %v", err, ErrDisplayCredential)
	}
	if err := receive(t, regression, "the regression"); !errors.Is(err, ErrDisplayAcknowledgmentRegression) {
		t.Errorf("regressed acknowledgment = %v, want %v", err, ErrDisplayAcknowledgmentRegression)
	}
	if err := receive(t, unknown, "the unknown credential"); !errors.Is(err, ErrDisplayCredential) {
		t.Errorf("acknowledgment with an unknown credential = %v, want %v", err, ErrDisplayCredential)
	}
	if sizes := gate.batchSizes(); !slices.Equal(sizes, []int{1, 6}) {
		t.Fatalf("batch sizes = %v, want [1 6]", sizes)
	}
	for index, want := range []int64{1, 2, 0, 4, 50, 7} {
		if position := storedStreamPosition(t, installationStore, displays[index].id); position != want {
			t.Errorf("Display %d stored position %d, want %d", index, position, want)
		}
	}
}

// TestFailedAcknowledgmentRollsBackItsPartialWrite proves that the savepoint
// of an acknowledgment undoes what its failed statement had changed, while
// the other acknowledgments of the batch commit.
func TestFailedAcknowledgmentRollsBackItsPartialWrite(t *testing.T) {
	t.Parallel()
	installationStore := openEventTestInstallation(t)
	displays := createAcknowledgmentTestDisplays(t, installationStore, 4)
	// RAISE(FAIL) keeps the changes that the statement made before it.
	failDisplayUpdates(t, installationStore, displays[2].id, "FAIL")
	gate, held, queued := queueBehindHeldBatch(t, installationStore, displays)
	gate.open()

	if err := receive(t, held, "the held acknowledgment"); err != nil {
		t.Fatalf("record the held acknowledgment: %v", err)
	}
	for index, result := range queued {
		err := receive(t, result, "a queued acknowledgment")
		if index+1 == 2 {
			if err == nil {
				t.Error("the failed acknowledgment returned nil")
			}
			continue
		}
		if err != nil {
			t.Errorf("acknowledgment %d in the batch of a failure: %v", index+1, err)
		}
	}
	for index, want := range []int64{1, 2, 0, 4} {
		if position := storedStreamPosition(t, installationStore, displays[index].id); position != want {
			t.Errorf("Display %d stored position %d, want %d", index, position, want)
		}
	}
}

// TestBatchWideFailureFailsEveryAcknowledgment proves that a failure that
// ends the whole transaction fails every acknowledgment of the batch, stores
// none of them, and leaves the writer usable.
func TestBatchWideFailureFailsEveryAcknowledgment(t *testing.T) {
	t.Parallel()
	installationStore := openEventTestInstallation(t)
	displays := createAcknowledgmentTestDisplays(t, installationStore, 5)
	// RAISE(ROLLBACK) rolls back the whole transaction, so the savepoint of
	// the acknowledgment is gone too.
	failDisplayUpdates(t, installationStore, displays[2].id, "ROLLBACK")
	gate, held, queued := queueBehindHeldBatch(t, installationStore, displays)
	gate.open()

	if err := receive(t, held, "the held acknowledgment"); err != nil {
		t.Fatalf("record the held acknowledgment: %v", err)
	}
	for index, result := range queued {
		if err := receive(t, result, "a queued acknowledgment"); err == nil {
			t.Errorf("acknowledgment %d of a failed batch returned nil", index+1)
		}
	}
	for index, want := range []int64{1, 0, 0, 0, 0} {
		if position := storedStreamPosition(t, installationStore, displays[index].id); position != want {
			t.Errorf("Display %d stored position %d, want %d", index, position, want)
		}
	}
	ctx := systemactor.NewContext(t.Context(), systemactor.Display)
	if err := receive(t, recordAsync(ctx, installationStore, displays[3], 9), "the next batch"); err != nil {
		t.Fatalf("record an acknowledgment after the failed batch: %v", err)
	}
	if position := storedStreamPosition(t, installationStore, displays[3].id); position != 9 {
		t.Fatalf("stored position %d after the failed batch, want 9", position)
	}
}

// TestCanceledQueuedAcknowledgmentIsNotStored proves that a request whose
// context ends before a batch takes its acknowledgment gets the error at
// once, and that no batch stores the acknowledgment.
func TestCanceledQueuedAcknowledgmentIsNotStored(t *testing.T) {
	t.Parallel()
	installationStore := openEventTestInstallation(t)
	displays := createAcknowledgmentTestDisplays(t, installationStore, 2)
	gate := holdFirstAcknowledgmentBatch(t, installationStore, holdBeforeBegin)
	ctx := systemactor.NewContext(t.Context(), systemactor.Display)
	canceledCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	held := recordAsync(ctx, installationStore, displays[0], 1)
	gate.waitStarted(t)
	canceled := recordAsync(canceledCtx, installationStore, displays[1], 2)
	waitForPendingAcknowledgments(t, installationStore, 1)
	cancel()
	// The request stops waiting while the batch before it is still held.
	if err := receive(t, canceled, "the canceled acknowledgment"); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled acknowledgment = %v, want %v", err, context.Canceled)
	}
	gate.open()
	if err := receive(t, held, "the held acknowledgment"); err != nil {
		t.Fatalf("record the held acknowledgment: %v", err)
	}
	waitForIdleCommitter(t, installationStore)
	if position := storedStreamPosition(t, installationStore, displays[1].id); position != 0 {
		t.Fatalf("a canceled acknowledgment that waited for its batch was stored at %d", position)
	}
}

// TestCanceledAcknowledgmentInABatchGetsTheBatchOutcome proves that a
// request whose acknowledgment a batch has taken gets the outcome of that
// batch, also after its context ends. The caller advances its ledger only on
// nil, so the ledger then agrees with the store.
func TestCanceledAcknowledgmentInABatchGetsTheBatchOutcome(t *testing.T) {
	t.Parallel()
	installationStore := openEventTestInstallation(t)
	displays := createAcknowledgmentTestDisplays(t, installationStore, 1)
	gate := holdFirstAcknowledgmentBatch(t, installationStore, holdBeforeCommit)
	ctx, cancel := context.WithCancel(systemactor.NewContext(t.Context(), systemactor.Display))
	defer cancel()

	result := recordAsync(ctx, installationStore, displays[0], 1)
	gate.waitStarted(t)
	cancel()
	requireNoResult(t, result, "a canceled acknowledgment in a held batch")
	gate.open()
	if err := receive(t, result, "the canceled acknowledgment"); err != nil {
		t.Fatalf("canceled acknowledgment of a committed batch = %v, want nil", err)
	}
	if position := storedStreamPosition(t, installationStore, displays[0].id); position != 1 {
		t.Fatalf("stored position %d, want 1", position)
	}
}

// TestCloseWaitsForARunningAcknowledgmentBatch proves that Close does not
// close the database under a batch that has begun, so no acknowledgment
// writes after Close returns. Close fails the acknowledgments that no batch
// took, and refuses new ones.
func TestCloseWaitsForARunningAcknowledgmentBatch(t *testing.T) {
	t.Parallel()
	dataDir := t.TempDir()
	if err := Initialize(hostMaintenanceContext(t.Context()), dataDir); err != nil {
		t.Fatalf("initialize database: %v", err)
	}
	installationStore, openErr := Open(hostMaintenanceContext(t.Context()), dataDir)
	if openErr != nil {
		t.Fatalf("open database: %v", openErr)
	}
	var closeOnce sync.Once
	closeStore := func() error {
		closeErr := errors.New("already closed")
		closeOnce.Do(func() { closeErr = installationStore.Close() })
		return closeErr
	}
	// Registered before the gate, so it runs after the gate opens.
	t.Cleanup(func() { _ = closeStore() })
	displays := createAcknowledgmentTestDisplays(t, installationStore, 4)
	ctx := systemactor.NewContext(t.Context(), systemactor.Display)
	gate, held, queued := queueBehindHeldBatch(t, installationStore, displays)

	closed := make(chan error, 1)
	go func() { closed <- closeStore() }()
	waitForBatcher(t, installationStore, "closed", func(batcher *acknowledgmentBatcher) bool {
		return batcher.closed
	})
	requireNoResult(t, closed, "Close")
	gate.open()
	if err := receive(t, held, "the held acknowledgment"); err != nil {
		t.Fatalf("record the acknowledgment of the running batch: %v", err)
	}
	for index, result := range queued {
		if err := receive(t, result, "a queued acknowledgment"); !errors.Is(err, errAcknowledgmentsClosed) {
			t.Errorf("queued acknowledgment %d at Close = %v, want %v", index+1, err, errAcknowledgmentsClosed)
		}
	}
	if err := receive(t, closed, "Close"); err != nil {
		t.Fatalf("close database: %v", err)
	}
	if err := installationStore.Displays().RecordDisplayFrameAcknowledgment(
		ctx, displays[0].credentialHash, acknowledgmentAt(displays[0].id, 2), true,
	); !errors.Is(err, errAcknowledgmentsClosed) {
		t.Fatalf("acknowledgment after Close = %v, want %v", err, errAcknowledgmentsClosed)
	}
	reopened, reopenErr := Open(hostMaintenanceContext(t.Context()), dataDir)
	if reopenErr != nil {
		t.Fatalf("reopen database: %v", reopenErr)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	for index, want := range []int64{1, 0, 0, 0} {
		if position := storedStreamPosition(t, reopened, displays[index].id); position != want {
			t.Errorf("Display %d stored position %d, want %d", index, position, want)
		}
	}
}
