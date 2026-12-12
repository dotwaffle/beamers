package displaystream

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

const (
	proofKeyBytes = 32
	// proofVersion prefixes every acknowledgment proof.
	proofVersion = "v1"
	// proofDomain separates an acknowledgment proof from every other MAC of
	// the hub, such as the legacy snapshot token.
	proofDomain = "beamers.display.acknowledgment.v1"
	// maxProofBytes bounds the proof before it is decoded.
	maxProofBytes = 2048
)

// ErrInvalidProof means an acknowledgment proof is malformed, has a bad MAC,
// or comes from another signing epoch.
var ErrInvalidProof = errors.New("invalid Display acknowledgment proof")

// FrameTicket orders the frames of one process. The cursor and the sequence
// are taken together, so a frame with a higher sequence never names a lower
// stream position.
type FrameTicket struct {
	Cursor
	Sequence uint64
}

// ProofState is what an acknowledgment proof binds: the Display, the frame
// identity, the versions, the stream position and the revision tuple of the
// frame. IssuedAt is the projection instant of the frame. A proof is fresh
// before ValidUntil.
type ProofState struct {
	Epoch                         uint64    `json:"epoch"`
	DisplayID                     int64     `json:"display_id"`
	ProtocolVersion               string    `json:"protocol_version"`
	AssetVersion                  string    `json:"asset_version"`
	MarkupVersion                 string    `json:"markup_version"`
	StreamID                      string    `json:"stream_id"`
	StreamPosition                uint64    `json:"stream_position"`
	FrameSequence                 uint64    `json:"frame_sequence"`
	FrameDigest                   string    `json:"frame_digest"`
	InstallationThemeRevision     int64     `json:"installation_theme_revision"`
	EventThemeRevision            int64     `json:"event_theme_revision"`
	ActiveEventID                 int64     `json:"active_event_id"`
	ActivationGeneration          int64     `json:"activation_generation"`
	PublishedRevision             int64     `json:"published_revision"`
	StageMessageID                int64     `json:"stage_message_id"`
	StageMessageRevision          int64     `json:"stage_message_revision"`
	TechnicalDifficultiesID       int64     `json:"technical_difficulties_id"`
	TechnicalDifficultiesRevision int64     `json:"technical_difficulties_revision"`
	UrgentNoticeID                int64     `json:"urgent_notice_id"`
	UrgentNoticeRevision          int64     `json:"urgent_notice_revision"`
	EmergencyAlertID              int64     `json:"emergency_alert_id"`
	EmergencyAlertRevision        int64     `json:"emergency_alert_revision"`
	Standby                       bool      `json:"standby"`
	IssuedAt                      time.Time `json:"issued_at"`
	ValidUntil                    time.Time `json:"valid_until"`
	// NextRefreshAt is the content boundary of the frame: the first instant
	// at which its content is no longer current. Zero means no boundary.
	NextRefreshAt time.Time `json:"next_refresh_at,omitzero"`
}

// AcknowledgmentOrder places a proof relative to the frame that the
// acknowledgment ledger last recorded for its Display.
type AcknowledgmentOrder int

const (
	// AcknowledgmentLower names an older frame than the recorded one.
	AcknowledgmentLower AcknowledgmentOrder = iota + 1
	// AcknowledgmentSame names the recorded frame again.
	AcknowledgmentSame
	// AcknowledgmentHigher names a newer frame than the recorded one.
	AcknowledgmentHigher
)

// acknowledgmentRecord is the ledger entry of one Display. The one-slot
// channel is its lock, so a waiter can give up when its request ends.
// sequence is read and written only while the lock is held.
type acknowledgmentRecord struct {
	lock     chan struct{}
	sequence uint64
	// contentBoundary is the content boundary of the recorded frame. The
	// hub mutex guards it, because ContentBoundary reads it outside the
	// section.
	contentBoundary time.Time
}

// FrameTicket returns the stream cursor and the next frame sequence. The
// sequence is process-wide and never resets.
func (hub *Hub) FrameTicket() FrameTicket {
	hub.mu.Lock()
	defer hub.mu.Unlock()
	hub.frameSequence++
	return FrameTicket{
		Cursor:   Cursor{StreamID: hub.streamID, Position: hub.position},
		Sequence: hub.frameSequence,
	}
}

// AcknowledgmentProof signs state with the current signing epoch. The proof
// is opaque to the client.
func (hub *Hub) AcknowledgmentProof(state ProofState) string {
	hub.mu.Lock()
	state.Epoch = hub.proofEpoch
	key := hub.proofKey
	hub.mu.Unlock()
	payload, err := json.Marshal(state)
	if err != nil {
		// ProofState holds only strings, integers, a bool and times.
		panic("encode Display acknowledgment proof")
	}
	return proofVersion + "." +
		base64.RawURLEncoding.EncodeToString(payload) + "." +
		base64.RawURLEncoding.EncodeToString(proofMAC(key[:], payload))
}

// VerifyAcknowledgmentProof checks the MAC of a proof in constant time and
// returns the state it binds. A proof from another signing epoch fails. The
// caller checks the Display and the expiry.
func (hub *Hub) VerifyAcknowledgmentProof(proof string) (ProofState, error) {
	if len(proof) > maxProofBytes {
		return ProofState{}, ErrInvalidProof
	}
	version, rest, found := strings.Cut(proof, ".")
	if !found || version != proofVersion {
		return ProofState{}, ErrInvalidProof
	}
	encodedPayload, encodedMAC, found := strings.Cut(rest, ".")
	if !found {
		return ProofState{}, ErrInvalidProof
	}
	payload, err := base64.RawURLEncoding.DecodeString(encodedPayload)
	if err != nil {
		return ProofState{}, ErrInvalidProof
	}
	provided, err := base64.RawURLEncoding.DecodeString(encodedMAC)
	if err != nil {
		return ProofState{}, ErrInvalidProof
	}
	hub.mu.Lock()
	epoch := hub.proofEpoch
	key := hub.proofKey
	hub.mu.Unlock()
	if !hmac.Equal(provided, proofMAC(key[:], payload)) {
		return ProofState{}, ErrInvalidProof
	}
	decoder := json.NewDecoder(bytes.NewReader(payload))
	decoder.DisallowUnknownFields()
	var state ProofState
	if err := decoder.Decode(&state); err != nil || decoder.More() {
		return ProofState{}, ErrInvalidProof
	}
	if state.Epoch != epoch {
		return ProofState{}, ErrInvalidProof
	}
	return state, nil
}

// RotateProofEpoch starts a new signing epoch with a new random key. No proof
// signed before it verifies after it. It drops every acknowledgment ledger
// record, so no record outlives the proofs that it orders. The stream cursor
// and the stream ID stay, so event stream continuity stays.
//
// A section that is running keeps its record until it ends. The Restore
// path drains every request before it rotates, so no section runs then.
func (hub *Hub) RotateProofEpoch() {
	var key [proofKeyBytes]byte
	_, _ = rand.Read(key[:])
	hub.mu.Lock()
	defer hub.mu.Unlock()
	hub.proofKey = key
	hub.proofEpoch++
	hub.ledger = make(map[int64]*acknowledgmentRecord)
}

// SequenceAcknowledgment runs the acknowledgment section of one Display. It
// serializes the sections of that Display, compares the frame sequence of
// state with the recorded one, and calls record with the result. The
// recorded sequence advances only when record succeeds, asks to advance,
// and the proof names a newer frame. A failed record leaves it unchanged.
//
// The caller has authenticated the Display and verified the proof, so the
// ledger creates a record only for a known Display. The hub mutex is not
// held while record runs.
func (hub *Hub) SequenceAcknowledgment(
	ctx context.Context,
	state ProofState,
	record func(AcknowledgmentOrder) (advance bool, err error),
) error {
	hub.mu.Lock()
	if state.Epoch != hub.proofEpoch {
		hub.mu.Unlock()
		return ErrInvalidProof
	}
	entry := hub.ledger[state.DisplayID]
	if entry == nil {
		entry = &acknowledgmentRecord{lock: make(chan struct{}, 1)}
		hub.ledger[state.DisplayID] = entry
	}
	queued, contended := hub.acknowledgmentQueued, hub.acknowledgmentContended
	hub.mu.Unlock()
	if queued != nil {
		queued(state.DisplayID)
	}
	select {
	case entry.lock <- struct{}{}:
	default:
		if contended != nil {
			contended(state.DisplayID)
		}
		select {
		case entry.lock <- struct{}{}:
		case <-ctx.Done():
			return context.Cause(ctx)
		}
	}
	defer func() { <-entry.lock }()
	order := AcknowledgmentSame
	switch {
	case state.FrameSequence < entry.sequence:
		order = AcknowledgmentLower
	case state.FrameSequence > entry.sequence:
		order = AcknowledgmentHigher
	}
	advance, err := record(order)
	if err != nil {
		return err
	}
	if advance && order == AcknowledgmentHigher {
		entry.sequence = state.FrameSequence
		hub.mu.Lock()
		entry.contentBoundary = state.NextRefreshAt
		hub.mu.Unlock()
	}
	return nil
}

// ContentBoundary returns the content boundary of the frame that the ledger
// last recorded for a Display. It is zero when the frame has no boundary,
// and when the ledger holds no record: after a restart or a proof epoch
// rotation, until the next fresh acknowledgment.
func (hub *Hub) ContentBoundary(displayID int64) time.Time {
	hub.mu.Lock()
	defer hub.mu.Unlock()
	if entry := hub.ledger[displayID]; entry != nil {
		return entry.contentBoundary
	}
	return time.Time{}
}

// AcknowledgmentRecordCount returns the number of Displays in the ledger.
func (hub *Hub) AcknowledgmentRecordCount() int {
	hub.mu.Lock()
	defer hub.mu.Unlock()
	return len(hub.ledger)
}

func proofMAC(key, payload []byte) []byte {
	signature := hmac.New(sha256.New, key)
	_, _ = signature.Write([]byte(proofDomain))
	_, _ = signature.Write([]byte{0})
	_, _ = signature.Write(payload)
	return signature.Sum(nil)
}
