package displaystream

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestHubDisconnectsSlowSubscriberWithoutBlockingPublisher(t *testing.T) {
	hub, err := New("test-stream", 1)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	subscription := hub.Subscribe(0)
	t.Cleanup(subscription.Close)

	hub.Publish()
	published := make(chan Cursor, 1)
	go func() {
		published <- hub.Publish()
	}()

	select {
	case cursor := <-published:
		if cursor.StreamID != "test-stream" || cursor.Position != 2 {
			t.Errorf("Publish cursor = %+v, want test-stream position 2", cursor)
		}
	case <-time.After(time.Second):
		t.Fatal("Publish blocked behind slow subscriber")
	}

	first, ok := <-subscription.Notifications
	if !ok || first.Position != 1 {
		t.Fatalf("first notification = %+v, %t, want position 1", first, ok)
	}
	if _, ok := <-subscription.Notifications; ok {
		t.Fatal("slow subscriber remained connected")
	}
}

func TestHubBridgesSnapshotToStreamWithoutHistory(t *testing.T) {
	hub, err := New("test-stream", 1)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	hub.Publish()
	cursor := hub.Cursor()
	hub.Publish()

	subscription := hub.Subscribe(cursor.Position)
	t.Cleanup(subscription.Close)
	notification := <-subscription.Notifications
	if notification.StreamID != cursor.StreamID || notification.Position != 2 {
		t.Fatalf("bridged notification = %+v, want test-stream position 2", notification)
	}
}

func TestHubCountsConnectedDisplayIdentities(t *testing.T) {
	hub, err := New("test-stream", 1)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	first := hub.SubscribeDisplay(0, 7)
	duplicate := hub.SubscribeDisplay(0, 7)
	second := hub.SubscribeDisplay(0, 8)
	t.Cleanup(first.Close)
	t.Cleanup(duplicate.Close)
	t.Cleanup(second.Close)

	if found := hub.DisplayCount(); found != 2 {
		t.Fatalf("connected Display identities = %d, want 2", found)
	}
	first.Close()
	if found := hub.DisplayCount(); found != 2 {
		t.Fatalf("connected Display identities after duplicate close = %d, want 2", found)
	}
	duplicate.Close()
	if found := hub.DisplayCount(); found != 1 {
		t.Fatalf("connected Display identities after final close = %d, want 1", found)
	}
}

func TestHubAuthenticatesExactSnapshotTuple(t *testing.T) {
	hub, err := New("test-stream", 1)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	state := SnapshotState{
		Cursor:    Cursor{StreamID: "test-stream", Position: 3},
		DisplayID: 7, ProtocolVersion: "beamers.display.v1",
		ActiveEventID: 11, ActivationGeneration: 2, PublishedRevision: 5,
	}
	token := hub.SnapshotToken(state)
	if !hub.ValidSnapshotToken(token, state) {
		t.Fatal("issued snapshot token did not validate")
	}
	state.PublishedRevision++
	if hub.ValidSnapshotToken(token, state) {
		t.Fatal("snapshot token validated a different revision tuple")
	}
}

func TestFrameTicketTakesCursorAndSequenceTogether(t *testing.T) {
	hub, err := New("test-stream", 1)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	first := hub.FrameTicket()
	hub.Publish()
	second := hub.FrameTicket()
	if first.StreamID != "test-stream" || first.Position != 0 || first.Sequence != 1 {
		t.Fatalf("first ticket = %+v, want position 0 and sequence 1", first)
	}
	if second.Position != 1 || second.Sequence != 2 {
		t.Fatalf("second ticket = %+v, want position 1 and sequence 2", second)
	}

	var wait sync.WaitGroup
	tickets := make(chan FrameTicket, 64)
	for range 64 {
		wait.Go(func() {
			tickets <- hub.FrameTicket()
			hub.Publish()
		})
	}
	wait.Wait()
	close(tickets)
	positions := make(map[uint64]uint64)
	for ticket := range tickets {
		if _, duplicate := positions[ticket.Sequence]; duplicate {
			t.Fatalf("sequence %d issued twice", ticket.Sequence)
		}
		positions[ticket.Sequence] = ticket.Position
	}
	for sequence, position := range positions {
		for other, otherPosition := range positions {
			if other > sequence && otherPosition < position {
				t.Fatalf("sequence %d names position %d below sequence %d at %d",
					other, otherPosition, sequence, position)
			}
		}
	}
}

func testProofState() ProofState {
	issued := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	return ProofState{
		DisplayID: 7, ProtocolVersion: "beamers.display.v1", AssetVersion: "asset",
		MarkupVersion: "beamers.display.markup.v1", StreamID: "test-stream",
		StreamPosition: 41, FrameSequence: 812, FrameDigest: "digest",
		InstallationThemeRevision: 3, EventThemeRevision: 7,
		ActiveEventID: 1, ActivationGeneration: 2, PublishedRevision: 3,
		UrgentNoticeID: 4, UrgentNoticeRevision: 5, Standby: false,
		IssuedAt: issued, ValidUntil: issued.Add(30 * time.Second),
	}
}

func TestAcknowledgmentProofRoundTripsAndRefusesForgery(t *testing.T) {
	hub, err := New("test-stream", 1)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	state := testProofState()
	proof := hub.AcknowledgmentProof(state)
	verified, err := hub.VerifyAcknowledgmentProof(proof)
	if err != nil {
		t.Fatalf("verify proof: %v", err)
	}
	if verified != state {
		t.Fatalf("verified proof state differs from the signed state")
	}

	other, err := New("test-stream", 1)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	version, rest, _ := strings.Cut(proof, ".")
	payload, mac, _ := strings.Cut(rest, ".")
	tampered := []byte(mac)
	tampered[0] ^= 1
	forgedPayload := []byte(payload)
	forgedPayload[len(forgedPayload)/2] ^= 1
	snapshotToken := hub.SnapshotToken(SnapshotState{
		Cursor: Cursor{StreamID: "test-stream", Position: 41}, DisplayID: 7,
	})
	// A payload signed with the right key but without the domain, or with
	// the right key and another epoch, does not verify.
	decodedPayload, err := base64.RawURLEncoding.DecodeString(payload)
	if err != nil {
		t.Fatalf("decode proof payload: %v", err)
	}
	undomained := hmac.New(sha256.New, hub.proofKey[:])
	_, _ = undomained.Write(decodedPayload)
	otherEpoch := state
	otherEpoch.Epoch = hub.proofEpoch + 5
	otherEpochPayload, err := json.Marshal(otherEpoch)
	if err != nil {
		t.Fatalf("encode other epoch payload: %v", err)
	}
	for name, candidate := range map[string]string{
		"without domain": version + "." + payload + "." +
			base64.RawURLEncoding.EncodeToString(undomained.Sum(nil)),
		"other epoch": version + "." +
			base64.RawURLEncoding.EncodeToString(otherEpochPayload) + "." +
			base64.RawURLEncoding.EncodeToString(proofMAC(hub.proofKey[:], otherEpochPayload)),
		"forged MAC":        version + "." + payload + "." + string(tampered),
		"forged payload":    version + "." + string(forgedPayload) + "." + mac,
		"other version":     "v2." + rest,
		"missing MAC":       version + "." + payload,
		"other process":     other.AcknowledgmentProof(state),
		"snapshot token":    snapshotToken,
		"token in MAC slot": version + "." + payload + "." + snapshotToken,
		"oversized":         proof + strings.Repeat("A", maxProofBytes),
	} {
		if _, err := hub.VerifyAcknowledgmentProof(candidate); !errors.Is(err, ErrInvalidProof) {
			t.Errorf("%s verified with error %v, want ErrInvalidProof", name, err)
		}
	}
}

func TestRotateProofEpochRefusesEarlierProofsAndKeepsTheStream(t *testing.T) {
	hub, err := New("test-stream", 1)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	hub.Publish()
	before := hub.AcknowledgmentProof(testProofState())
	state, err := hub.VerifyAcknowledgmentProof(before)
	if err != nil {
		t.Fatalf("verify proof before rotation: %v", err)
	}
	if err := hub.SequenceAcknowledgment(t.Context(), state, func(AcknowledgmentOrder) (bool, error) {
		return true, nil
	}); err != nil {
		t.Fatalf("record before rotation: %v", err)
	}
	if count := hub.AcknowledgmentRecordCount(); count != 1 {
		t.Fatalf("ledger records = %d, want 1", count)
	}
	ticket := hub.FrameTicket()
	key := hub.proofKey

	hub.RotateProofEpoch()

	if hub.proofKey == key {
		t.Fatal("rotation kept the signing key")
	}
	if _, err := hub.VerifyAcknowledgmentProof(before); !errors.Is(err, ErrInvalidProof) {
		t.Fatalf("proof from before rotation verified with error %v", err)
	}
	if err := hub.SequenceAcknowledgment(t.Context(), state, func(AcknowledgmentOrder) (bool, error) {
		t.Error("an earlier epoch reached the acknowledgment section")
		return false, nil
	}); !errors.Is(err, ErrInvalidProof) {
		t.Fatalf("section for an earlier epoch error = %v, want ErrInvalidProof", err)
	}
	if count := hub.AcknowledgmentRecordCount(); count != 0 {
		t.Fatalf("ledger records after rotation = %d, want 0", count)
	}
	if cursor := hub.Cursor(); cursor.StreamID != "test-stream" || cursor.Position != 1 {
		t.Fatalf("cursor after rotation = %+v, want test-stream position 1", cursor)
	}
	if next := hub.FrameTicket(); next.Sequence != ticket.Sequence+1 {
		t.Fatalf("sequence after rotation = %d, want %d", next.Sequence, ticket.Sequence+1)
	}
	if _, err := hub.VerifyAcknowledgmentProof(hub.AcknowledgmentProof(testProofState())); err != nil {
		t.Fatalf("proof in the new epoch: %v", err)
	}
}

// fakeAcknowledgmentStore records frame sequences as the durable write of an
// acknowledgment section would.
type fakeAcknowledgmentStore struct {
	mu       sync.Mutex
	recorded []uint64
}

func (store *fakeAcknowledgmentStore) record(sequence uint64) {
	store.mu.Lock()
	defer store.mu.Unlock()
	store.recorded = append(store.recorded, sequence)
}

func (store *fakeAcknowledgmentStore) last() uint64 {
	store.mu.Lock()
	defer store.mu.Unlock()
	if len(store.recorded) == 0 {
		return 0
	}
	return store.recorded[len(store.recorded)-1]
}

// freshWrite is the record callback of a fresh acknowledgment: it writes
// only a newer frame and refuses an older one.
func freshWrite(store *fakeAcknowledgmentStore, sequence uint64, entered chan<- struct{}, release <-chan struct{}) func(AcknowledgmentOrder) (bool, error) {
	return func(order AcknowledgmentOrder) (bool, error) {
		if entered != nil {
			entered <- struct{}{}
		}
		if release != nil {
			<-release
		}
		if order != AcknowledgmentHigher {
			return false, errors.New("stale frame")
		}
		store.record(sequence)
		return true, nil
	}
}

func TestSequenceAcknowledgmentRecordsTheNewestFrame(t *testing.T) {
	hub, err := New("test-stream", 1)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	state := testProofState()
	state.Epoch = 0
	first, second := state, state
	first.FrameSequence, second.FrameSequence = 41, 42

	var store fakeAcknowledgmentStore
	if err := hub.SequenceAcknowledgment(t.Context(), second, freshWrite(&store, 42, nil, nil)); err != nil {
		t.Fatalf("record sequence 42: %v", err)
	}
	var lower AcknowledgmentOrder
	if err := hub.SequenceAcknowledgment(t.Context(), first, func(found AcknowledgmentOrder) (bool, error) {
		lower = found
		return freshWrite(&store, 41, nil, nil)(found)
	}); err == nil || lower != AcknowledgmentLower {
		t.Fatalf("sequence 41 after 42 = %v, %v; want a refused AcknowledgmentLower", lower, err)
	}
	if store.last() != 42 {
		t.Fatalf("recorded sequence = %d, want 42", store.last())
	}
	// A record callback that asks to advance on an older frame cannot move
	// the ledger back.
	if err := hub.SequenceAcknowledgment(t.Context(), first, func(AcknowledgmentOrder) (bool, error) {
		return true, nil
	}); err != nil {
		t.Fatalf("advance on an older frame: %v", err)
	}
	var order AcknowledgmentOrder
	if err := hub.SequenceAcknowledgment(t.Context(), second, func(found AcknowledgmentOrder) (bool, error) {
		order = found
		return false, nil
	}); err != nil || order != AcknowledgmentSame {
		t.Fatalf("retry of sequence 42 = %v, %v; want AcknowledgmentSame", order, err)
	}
}

func TestSequenceAcknowledgmentKeepsTheRecordAfterAFailedWrite(t *testing.T) {
	hub, err := New("test-stream", 1)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	state := testProofState()
	state.Epoch = 0
	state.FrameSequence = 41
	if err := hub.SequenceAcknowledgment(t.Context(), state, func(AcknowledgmentOrder) (bool, error) {
		return true, nil
	}); err != nil {
		t.Fatalf("record sequence 41: %v", err)
	}
	failed := state
	failed.FrameSequence = 42
	writeErr := errors.New("storage unavailable")
	if err := hub.SequenceAcknowledgment(t.Context(), failed, func(AcknowledgmentOrder) (bool, error) {
		return true, writeErr
	}); !errors.Is(err, writeErr) {
		t.Fatalf("failed write error = %v", err)
	}
	// A section that writes without asking to advance, such as an expired
	// proof that reports renderer_unstable, leaves the record unchanged too.
	var orders []AcknowledgmentOrder
	for _, sequence := range []uint64{41, 42, 42} {
		retry := state
		retry.FrameSequence = sequence
		if err := hub.SequenceAcknowledgment(t.Context(), retry, func(found AcknowledgmentOrder) (bool, error) {
			orders = append(orders, found)
			return false, nil
		}); err != nil {
			t.Fatalf("order sequence %d: %v", sequence, err)
		}
	}
	if orders[0] != AcknowledgmentSame || orders[1] != AcknowledgmentHigher ||
		orders[2] != AcknowledgmentHigher {
		t.Fatalf("orders after a failed write = %v, want Same for 41 and Higher for 42 twice", orders)
	}
}

// TestSequenceAcknowledgmentSerializesOneDisplay runs the interleaving where
// two acknowledgments of one Display overlap: sequence 41 is inside its
// section when sequence 42 arrives. The section of 42 must wait, so the store
// ends with 42 recorded. Run it with -race -count=20.
func TestSequenceAcknowledgmentSerializesOneDisplay(t *testing.T) {
	hub, err := New("test-stream", 1)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	state := testProofState()
	state.Epoch = 0
	first, second := state, state
	first.FrameSequence, second.FrameSequence = 41, 42
	queued := make(chan struct{}, 2)
	hub.acknowledgmentQueued = func(int64) { queued <- struct{}{} }

	var store fakeAcknowledgmentStore
	firstEntered := make(chan struct{}, 1)
	releaseFirst := make(chan struct{})
	firstDone := make(chan error, 1)
	go func() {
		firstDone <- hub.SequenceAcknowledgment(context.Background(), first, freshWrite(&store, 41, firstEntered, releaseFirst))
	}()
	<-queued
	<-firstEntered

	secondEntered := make(chan struct{}, 1)
	secondDone := make(chan error, 1)
	go func() {
		secondDone <- hub.SequenceAcknowledgment(context.Background(), second, freshWrite(&store, 42, secondEntered, nil))
	}()
	<-queued
	secondErr := error(nil)
	secondFinished := false
	select {
	case <-secondEntered:
		// Only a broken lock lets 42 in while 41 is inside. Let it finish
		// first, which is the interleaving the lock must prevent.
		secondErr, secondFinished = <-secondDone, true
	case <-time.After(20 * time.Millisecond):
	}
	close(releaseFirst)
	if err := <-firstDone; err != nil {
		t.Fatalf("record sequence 41: %v", err)
	}
	if !secondFinished {
		secondErr = <-secondDone
	}
	if secondErr != nil {
		t.Fatalf("record sequence 42: %v", secondErr)
	}
	if got := store.last(); got != 42 {
		t.Fatalf("recorded sequence = %d after overlapping acknowledgments, want 42", got)
	}
}

func TestSequenceAcknowledgmentHonorsCancellation(t *testing.T) {
	hub, err := New("test-stream", 1)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	state := testProofState()
	state.Epoch = 0
	queued := make(chan struct{}, 2)
	hub.acknowledgmentQueued = func(int64) { queued <- struct{}{} }
	release := make(chan struct{})
	entered := make(chan struct{}, 1)
	done := make(chan error, 1)
	go func() {
		done <- hub.SequenceAcknowledgment(context.Background(), state, func(AcknowledgmentOrder) (bool, error) {
			entered <- struct{}{}
			<-release
			return false, nil
		})
	}()
	<-queued
	<-entered
	ctx, cancel := context.WithCancel(t.Context())
	waiting := make(chan error, 1)
	go func() {
		waiting <- hub.SequenceAcknowledgment(ctx, state, func(AcknowledgmentOrder) (bool, error) {
			return false, nil
		})
	}()
	<-queued
	cancel()
	if err := <-waiting; !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled waiter error = %v, want context.Canceled", err)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatalf("first section: %v", err)
	}
}
