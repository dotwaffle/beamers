package displays

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/dotwaffle/beamers/internal/auth"
	"github.com/dotwaffle/beamers/internal/displaystream"
)

type frameAcknowledgmentTest struct {
	service       *Service
	hub           *displaystream.Hub
	administrator auth.Account
	credential    string
	displayID     int
	mu            sync.Mutex
	now           time.Time
}

func (test *frameAcknowledgmentTest) clock() time.Time {
	test.mu.Lock()
	defer test.mu.Unlock()
	return test.now
}

func (test *frameAcknowledgmentTest) setClock(now time.Time) {
	test.mu.Lock()
	defer test.mu.Unlock()
	test.now = now
}

// openFrameAcknowledgmentTest enrolls one Display in a real store and
// returns its credential.
func openFrameAcknowledgmentTest(t *testing.T) *frameAcknowledgmentTest {
	t.Helper()
	storage, administrator, _ := openDisplayThemeTest(t)
	test := &frameAcknowledgmentTest{
		administrator: administrator, now: time.Date(2026, 7, 28, 1, 0, 0, 0, time.UTC),
	}
	random := bytes.Repeat([]byte{3}, 2*(enrollmentCodeBytes+displayTokenBytes))
	service, err := New(storage, Config{
		Now: test.clock, Random: bytes.NewReader(random), EnrollmentTTL: 10 * time.Minute,
	})
	if err != nil {
		t.Fatalf("create Display service: %v", err)
	}
	issued, err := service.EnrollmentForBrowser(t.Context(), "", "")
	if err != nil {
		t.Fatalf("issue Enrollment: %v", err)
	}
	claimed, err := service.ClaimEnrollment(t.Context(), administrator, ClaimInput{
		Code: issued.Code, Name: "Stage Left", CommandID: "claim-stage-left",
	})
	if err != nil {
		t.Fatalf("claim Display: %v", err)
	}
	hub, err := displaystream.New("test-stream", 1)
	if err != nil {
		t.Fatalf("create hub: %v", err)
	}
	test.service, test.hub, test.credential, test.displayID = service, hub, issued.Credential, claimed.ID
	return test
}

// proof signs and verifies a proof of this Display, so its epoch is the
// hub's.
func (test *frameAcknowledgmentTest) proof(t *testing.T, sequence uint64, urgentNoticeID int64) displaystream.ProofState {
	t.Helper()
	now := test.clock()
	signed := test.hub.AcknowledgmentProof(displaystream.ProofState{
		DisplayID: int64(test.displayID), ProtocolVersion: protocolVersion,
		AssetVersion: AssetVersion(), MarkupVersion: MarkupContractVersion,
		StreamID: "test-stream", StreamPosition: 1, FrameSequence: sequence,
		FrameDigest: "digest", UrgentNoticeID: urgentNoticeID, UrgentNoticeRevision: 1,
		IssuedAt: now, ValidUntil: now.Add(proofLifetime),
	})
	state, err := test.hub.VerifyAcknowledgmentProof(signed)
	if err != nil {
		t.Fatalf("verify proof: %v", err)
	}
	return state
}

func (test *frameAcknowledgmentTest) status(t *testing.T) Status {
	t.Helper()
	statuses, err := test.service.List(t.Context(), test.administrator, test.hub)
	if err != nil {
		t.Fatalf("list Displays: %v", err)
	}
	for _, found := range statuses {
		if found.ID == test.displayID {
			return found
		}
	}
	t.Fatalf("Display %d is not listed", test.displayID)
	return Status{}
}

func appliedAt(t *testing.T, status Status) time.Time {
	t.Helper()
	if status.AppliedAt == nil {
		t.Fatal("Display has no applied state")
	}
	return *status.AppliedAt
}

// TestAcknowledgeFrameFollowsTheSequenceRules runs each rule of a frame
// acknowledgment through a real store and the real hub.
func TestAcknowledgeFrameFollowsTheSequenceRules(t *testing.T) {
	test := openFrameAcknowledgmentTest(t)
	start := test.clock()
	acknowledge := func(proof displaystream.ProofState, health FrameHealth) (FrameAcknowledgmentOutcome, error) {
		return test.service.AcknowledgeFrame(t.Context(), test.credential, proof, health, test.hub)
	}

	first := test.proof(t, 41, 7)
	if outcome, err := acknowledge(first, FrameHealth{ClockOffset: 3}); err != nil || outcome != FrameAcknowledgmentFresh {
		t.Fatalf("first acknowledgment = %q, %v", outcome, err)
	}
	if got := test.status(t); got.AppliedUrgentNoticeID != 7 || !appliedAt(t, got).Equal(start) {
		t.Fatalf("first applied state = %+v", got)
	}

	// A retry of the recorded frame writes nothing, also with other health.
	test.setClock(start.Add(time.Second))
	if outcome, err := acknowledge(first, FrameHealth{ClockOffset: 50}); err != nil || outcome != FrameAcknowledgmentRetry {
		t.Fatalf("retry = %q, %v", outcome, err)
	}
	if got := test.status(t); !appliedAt(t, got).Equal(start) || got.ClockOffset != 3 {
		t.Fatalf("retry changed the applied state: %+v", got)
	}
	// A retry that reports an unstable renderer records it and keeps AppliedAt.
	if outcome, err := acknowledge(first, FrameHealth{ClockOffset: 60, RendererUnstable: true}); err != nil || outcome != FrameAcknowledgmentUnstable {
		t.Fatalf("unstable retry = %q, %v", outcome, err)
	}
	if got := test.status(t); !appliedAt(t, got).Equal(start) || got.ClockOffset != 60 || got.DeliveryState != "unstable" {
		t.Fatalf("unstable retry state = %+v", got)
	}

	// A newer frame with the same state and health renews AppliedAt.
	test.setClock(start.Add(2 * time.Second))
	second := test.proof(t, 42, 7)
	if outcome, err := acknowledge(second, FrameHealth{ClockOffset: 60}); err != nil || outcome != FrameAcknowledgmentFresh {
		t.Fatalf("newer equal frame = %q, %v", outcome, err)
	}
	if got := test.status(t); !appliedAt(t, got).Equal(start.Add(2 * time.Second)) {
		t.Fatalf("newer equal frame AppliedAt = %v", got.AppliedAt)
	}

	// An older frame is stale.
	if _, err := acknowledge(first, FrameHealth{}); !errors.Is(err, ErrStaleFrame) {
		t.Fatalf("older frame error = %v, want ErrStaleFrame", err)
	}
	// An expired proof is stale, unless it reports an unstable renderer.
	third := test.proof(t, 43, 8)
	test.setClock(third.ValidUntil)
	if _, err := acknowledge(third, FrameHealth{}); !errors.Is(err, ErrStaleFrame) {
		t.Fatalf("expired proof error = %v, want ErrStaleFrame", err)
	}
	if outcome, err := acknowledge(third, FrameHealth{RendererUnstable: true}); err != nil || outcome != FrameAcknowledgmentUnstable {
		t.Fatalf("expired unstable report = %q, %v", outcome, err)
	}
	if got := test.status(t); got.AppliedUrgentNoticeID != 7 {
		t.Fatalf("expired proof changed the applied state: %+v", got)
	}
	// The expired frame did not advance the ledger, so an unexpired copy of
	// it is still fresh.
	test.setClock(start.Add(3 * time.Second))
	if outcome, err := acknowledge(test.proof(t, 43, 8), FrameHealth{}); err != nil || outcome != FrameAcknowledgmentFresh {
		t.Fatalf("frame 43 after its expired proof = %q, %v", outcome, err)
	}
	// A newer frame that reports an unstable renderer is still fresh.
	test.setClock(start.Add(4 * time.Second))
	if outcome, err := acknowledge(test.proof(t, 44, 9), FrameHealth{RendererUnstable: true}); err != nil || outcome != FrameAcknowledgmentFresh {
		t.Fatalf("newer unstable frame = %q, %v", outcome, err)
	}
	if got := test.status(t); got.AppliedUrgentNoticeID != 9 || !appliedAt(t, got).Equal(start.Add(4*time.Second)) {
		t.Fatalf("newer unstable frame state = %+v", got)
	}
}

func TestAcknowledgeFrameRefusesAnotherDisplayAndAnUnknownCredential(t *testing.T) {
	test := openFrameAcknowledgmentTest(t)
	other := test.proof(t, 1, 0)
	other.DisplayID++
	if _, err := test.service.AcknowledgeFrame(t.Context(), test.credential, other, FrameHealth{}, test.hub); !errors.Is(err, ErrInvalidAcknowledgment) {
		t.Fatalf("proof of another Display error = %v, want ErrInvalidAcknowledgment", err)
	}
	unknown := testDisplayCredential()
	if _, err := test.service.AcknowledgeFrame(t.Context(), unknown, test.proof(t, 1, 0), FrameHealth{}, test.hub); !errors.Is(err, ErrDisplayAuthentication) {
		t.Fatalf("unknown credential error = %v, want ErrDisplayAuthentication", err)
	}
	if _, err := test.service.AcknowledgeFrame(t.Context(), test.credential, test.proof(t, 1, 0), FrameHealth{ClockUncertainty: 1 << 40}, test.hub); !errors.Is(err, ErrInvalidAcknowledgment) {
		t.Fatalf("out of range health error = %v, want ErrInvalidAcknowledgment", err)
	}
	if count := test.hub.AcknowledgmentRecordCount(); count != 0 {
		t.Fatalf("refused acknowledgments created %d ledger records", count)
	}
}

type acknowledgmentLabel struct{}

// pausingSequencer wraps the hub. It reports when a section is about to wait
// for its Display, and pauses a labeled section after the comparison and
// before the durable write.
type pausingSequencer struct {
	hub     *displaystream.Hub
	queued  map[string]chan struct{}
	entered map[string]chan struct{}
	release map[string]chan struct{}
}

func (sequencer pausingSequencer) SequenceAcknowledgment(
	ctx context.Context,
	state displaystream.ProofState,
	record func(displaystream.AcknowledgmentOrder) (bool, error),
) error {
	label, _ := ctx.Value(acknowledgmentLabel{}).(string)
	sequencer.queued[label] <- struct{}{}
	return sequencer.hub.SequenceAcknowledgment(ctx, state, func(order displaystream.AcknowledgmentOrder) (bool, error) {
		sequencer.entered[label] <- struct{}{}
		<-sequencer.release[label]
		return record(order)
	})
}

// TestAcknowledgeFrameRecordsTheNewestOfTwoOverlappingFrames runs the
// interleaving where the acknowledgment of sequence 41 is inside its
// section when sequence 42 arrives. Sequence 42 must stay recorded. Run it
// with -race -count=20.
func TestAcknowledgeFrameRecordsTheNewestOfTwoOverlappingFrames(t *testing.T) {
	test := openFrameAcknowledgmentTest(t)
	older, newer := test.proof(t, 41, 7), test.proof(t, 42, 8)
	labels := []string{"older", "newer"}
	sequencer := pausingSequencer{
		hub: test.hub, queued: map[string]chan struct{}{},
		entered: map[string]chan struct{}{}, release: map[string]chan struct{}{},
	}
	for _, label := range labels {
		sequencer.queued[label] = make(chan struct{}, 1)
		sequencer.entered[label] = make(chan struct{}, 1)
		sequencer.release[label] = make(chan struct{})
	}
	done := map[string]chan error{"older": make(chan error, 1), "newer": make(chan error, 1)}
	acknowledge := func(label string, proof displaystream.ProofState) {
		ctx := context.WithValue(t.Context(), acknowledgmentLabel{}, label)
		_, err := test.service.AcknowledgeFrame(ctx, test.credential, proof, FrameHealth{}, sequencer)
		done[label] <- err
	}
	go acknowledge("older", older)
	<-sequencer.queued["older"]
	<-sequencer.entered["older"]
	go acknowledge("newer", newer)
	<-sequencer.queued["newer"]
	// The hub test TestSequenceAcknowledgmentSerializesOneDisplay proves
	// through its contended seam that 42 waits here. This test runs the
	// decisions of both acknowledgments in that order.
	close(sequencer.release["older"])
	olderErr := <-done["older"]
	<-sequencer.entered["newer"]
	close(sequencer.release["newer"])
	newerErr := <-done["newer"]
	if newerErr != nil {
		t.Fatalf("acknowledge sequence 42: %v", newerErr)
	}
	if olderErr != nil && !errors.Is(olderErr, ErrStaleFrame) {
		t.Fatalf("acknowledge sequence 41: %v", olderErr)
	}
	if got := test.status(t); got.AppliedUrgentNoticeID != 8 {
		t.Fatalf("applied Urgent Notice = %d after overlapping acknowledgments, want 8 of sequence 42",
			got.AppliedUrgentNoticeID)
	}
}

// laterSectionSequencer runs the section of the real hub, and moves the
// clock to at before the section records. It models an acknowledgment that
// waited behind another one.
type laterSectionSequencer struct {
	test *frameAcknowledgmentTest
	at   time.Time
}

func (sequencer laterSectionSequencer) SequenceAcknowledgment(
	ctx context.Context,
	state displaystream.ProofState,
	record func(displaystream.AcknowledgmentOrder) (bool, error),
) error {
	return sequencer.test.hub.SequenceAcknowledgment(ctx, state, func(order displaystream.AcknowledgmentOrder) (bool, error) {
		sequencer.test.setClock(sequencer.at)
		return record(order)
	})
}

// TestAcknowledgeFrameJudgesExpiryAndAppliedAtInsideTheSection guards the
// clock of an acknowledgment (final review, finding 3). A proof that was
// valid when the request arrived, but expired while it waited for its
// section, is refused. A fresh acknowledgment gets the time of its section
// as AppliedAt.
func TestAcknowledgeFrameJudgesExpiryAndAppliedAtInsideTheSection(t *testing.T) {
	test := openFrameAcknowledgmentTest(t)
	issued := test.clock()
	first := test.proof(t, 41, 7)
	test.setClock(issued.Add(proofLifetime - time.Second))
	_, err := test.service.AcknowledgeFrame(t.Context(), test.credential, first, FrameHealth{},
		laterSectionSequencer{test: test, at: issued.Add(proofLifetime + time.Second)})
	if !errors.Is(err, ErrStaleFrame) {
		t.Fatalf("acknowledgment that expired in its wait = %v, want ErrStaleFrame", err)
	}

	test.setClock(issued.Add(time.Hour))
	second := test.proof(t, 42, 8)
	section := issued.Add(time.Hour + 2*time.Second)
	if _, err = test.service.AcknowledgeFrame(t.Context(), test.credential, second, FrameHealth{},
		laterSectionSequencer{test: test, at: section}); err != nil {
		t.Fatalf("acknowledge sequence 42: %v", err)
	}
	if got := appliedAt(t, test.status(t)); !got.Equal(section) {
		t.Errorf("AppliedAt = %v, want the section time %v", got, section)
	}
}
