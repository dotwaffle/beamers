package store

import (
	"context"
	"errors"
	"sync"

	"github.com/dotwaffle/beamers/ent"
)

// maxAcknowledgmentBatch is the largest number of Display acknowledgments
// that one writer transaction commits.
const maxAcknowledgmentBatch = 64

// acknowledgmentSavepoint isolates one acknowledgment inside its batch.
const acknowledgmentSavepoint = "display_acknowledgment"

// errAcknowledgmentsClosed means the installation closed before the
// acknowledgment could join a batch.
var errAcknowledgmentsClosed = errors.New("installation storage is closed")

// acknowledgmentState is where one pending acknowledgment is. The batcher
// mutex guards it.
type acknowledgmentState uint8

const (
	// acknowledgmentQueued waits for a batch. Its request can still abandon
	// it.
	acknowledgmentQueued acknowledgmentState = iota
	// acknowledgmentTaken is in a batch. Its request waits for the outcome
	// of the batch, also after its context ends, so the caller learns
	// whether the store recorded it.
	acknowledgmentTaken
	// acknowledgmentAbandoned was left by its request before a batch took
	// it. No batch records it.
	acknowledgmentAbandoned
)

// pendingAcknowledgment is one Display acknowledgment that waits for a batch.
type pendingAcknowledgment struct {
	// apply records the acknowledgment inside the batch transaction. A
	// cancel of the request does not interrupt it.
	apply func(*ent.Tx) error
	state acknowledgmentState
	// result receives the outcome of a taken acknowledgment once.
	result chan error
}

// acknowledgmentBatcher commits Display acknowledgments in groups, with one
// fsync for each group. A committer goroutine runs only while acknowledgments
// wait. It takes the waiting acknowledgments in arrival order, up to
// maxAcknowledgmentBatch, and commits them in one writer transaction. An
// acknowledgment that arrives during a commit joins the next batch. No timer
// delays a batch, so a lone acknowledgment commits at once. The zero value
// is ready to use.
type acknowledgmentBatcher struct {
	mu        sync.Mutex
	pending   []*pendingAcknowledgment
	running   bool
	closed    bool
	committer sync.WaitGroup
	// batchStarted runs in the committer with the size of each batch,
	// before the batch begins its transaction. batchApplied runs after the
	// batch recorded its acknowledgments, before COMMIT. Tests set them
	// before the first acknowledgment to count and to hold batches.
	batchStarted func(size int)
	batchApplied func(size int)
}

// enqueueAcknowledgment adds an acknowledgment to the next batch and starts
// the committer when none runs.
func (installation *SQLite) enqueueAcknowledgment(item *pendingAcknowledgment) error {
	batcher := &installation.acknowledgments
	batcher.mu.Lock()
	if batcher.closed {
		batcher.mu.Unlock()
		return errAcknowledgmentsClosed
	}
	item.state = acknowledgmentQueued
	batcher.pending = append(batcher.pending, item)
	start := !batcher.running
	if start {
		batcher.running = true
		batcher.committer.Add(1)
	}
	batcher.mu.Unlock()
	if start {
		go installation.commitAcknowledgments()
	}
	return nil
}

// abandonAcknowledgment marks a queued acknowledgment as abandoned, so that
// no batch records it. It reports false when a batch has taken the
// acknowledgment already: the request must then wait for its outcome.
func (installation *SQLite) abandonAcknowledgment(item *pendingAcknowledgment) bool {
	batcher := &installation.acknowledgments
	batcher.mu.Lock()
	defer batcher.mu.Unlock()
	if item.state != acknowledgmentQueued {
		return false
	}
	item.state = acknowledgmentAbandoned
	return true
}

// takeAcknowledgmentBatch takes the next batch from the queue in arrival
// order, and skips abandoned acknowledgments. It reports false when the
// queue is empty, and the committer then ends.
func (batcher *acknowledgmentBatcher) takeAcknowledgmentBatch() (
	batch []*pendingAcknowledgment,
	closed bool,
	ok bool,
) {
	batcher.mu.Lock()
	defer batcher.mu.Unlock()
	for len(batch) == 0 {
		if len(batcher.pending) == 0 {
			batcher.running = false
			return nil, false, false
		}
		taken := 0
		for taken < len(batcher.pending) && len(batch) < maxAcknowledgmentBatch {
			item := batcher.pending[taken]
			taken++
			if item.state == acknowledgmentAbandoned {
				continue
			}
			item.state = acknowledgmentTaken
			batch = append(batch, item)
		}
		batcher.pending = append([]*pendingAcknowledgment(nil), batcher.pending[taken:]...)
	}
	return batch, batcher.closed, true
}

// commitAcknowledgments commits batches until no acknowledgment waits.
func (installation *SQLite) commitAcknowledgments() {
	batcher := &installation.acknowledgments
	defer batcher.committer.Done()
	for {
		batch, closed, ok := batcher.takeAcknowledgmentBatch()
		if !ok {
			return
		}
		if closed {
			// Close waits for this goroutine. A batch that has not begun
			// does not begin.
			for _, item := range batch {
				item.result <- errAcknowledgmentsClosed
			}
			continue
		}
		batcher.mu.Lock()
		batchStarted, batchApplied := batcher.batchStarted, batcher.batchApplied
		batcher.mu.Unlock()
		if batchStarted != nil {
			batchStarted(len(batch))
		}
		results := make([]error, len(batch))
		if err := installation.applyAcknowledgmentBatch(batch, results, batchApplied); err != nil {
			for index := range results {
				if results[index] == nil {
					results[index] = err
				}
			}
		}
		for index, item := range batch {
			item.result <- results[index]
		}
	}
}

// applyAcknowledgmentBatch records each acknowledgment of batch in one
// writer transaction, and puts the refusal of each acknowledgment in
// results. Each acknowledgment runs in a savepoint, so a refusal rolls back
// only that acknowledgment. The returned error means that the batch did not
// commit: it fails every acknowledgment that has no refusal. applied, when
// not nil, runs before COMMIT.
func (installation *SQLite) applyAcknowledgmentBatch(
	batch []*pendingAcknowledgment,
	results []error,
	applied func(size int),
) error {
	// The batch belongs to no one request: a cancel of one request must not
	// roll back the others.
	ctx := context.Background()
	transaction, err := installation.client.Tx(ctx)
	if err != nil {
		return opaqueError("begin Display acknowledgment batch", err)
	}
	defer func() {
		_ = transaction.Rollback()
	}()
	for index, item := range batch {
		// A failure of the savepoint itself can mean that SQLite rolled
		// back the whole transaction, so it stops the batch at once.
		if _, err = transaction.ExecContext(ctx, "SAVEPOINT "+acknowledgmentSavepoint); err != nil {
			return opaqueError("open the Display acknowledgment savepoint", err)
		}
		if results[index] = item.apply(transaction); results[index] != nil {
			if _, err = transaction.ExecContext(ctx, "ROLLBACK TO "+acknowledgmentSavepoint); err != nil {
				return opaqueError("roll back the Display acknowledgment savepoint", err)
			}
		}
		if _, err = transaction.ExecContext(ctx, "RELEASE "+acknowledgmentSavepoint); err != nil {
			return opaqueError("release the Display acknowledgment savepoint", err)
		}
	}
	if applied != nil {
		applied(len(batch))
	}
	if err = transaction.Commit(); err != nil {
		return opaqueError("commit Display acknowledgment batch", err)
	}
	return nil
}

// closeAcknowledgments refuses new acknowledgments, and waits until the
// committer has ended. A batch that has begun ends first, so no
// acknowledgment writes after Close closes the database. Queued
// acknowledgments that no batch took get errAcknowledgmentsClosed.
func (installation *SQLite) closeAcknowledgments() {
	batcher := &installation.acknowledgments
	batcher.mu.Lock()
	batcher.closed = true
	batcher.mu.Unlock()
	batcher.committer.Wait()
}
