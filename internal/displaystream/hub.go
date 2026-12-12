// Package displaystream provides bounded, revisioned Display invalidations.
package displaystream

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"sync"
)

const processStreamIDBytes = 16

// Cursor identifies one process-local stream position.
type Cursor struct {
	StreamID string
	Position uint64
}

// Subscription is one bounded stream consumer.
type Subscription struct {
	Notifications <-chan Cursor
	closeOnce     sync.Once
	close         func()
}

type subscriber struct {
	notifications chan Cursor
	displayID     int64
}

// Close releases the subscription.
func (subscription *Subscription) Close() {
	subscription.closeOnce.Do(subscription.close)
}

// Hub fans bounded invalidations out without retaining event history.
type Hub struct {
	mu            sync.Mutex
	streamID      string
	position      uint64
	queueCapacity int
	nextID        uint64
	subscribers   map[uint64]subscriber
	frameSequence uint64
	proofEpoch    uint64
	proofKey      [proofKeyBytes]byte
	ledger        map[int64]*acknowledgmentRecord
	// acknowledgmentQueued is a test seam. It runs when an acknowledgment
	// section is about to wait for the lock of its Display.
	acknowledgmentQueued func(displayID int64)
	// acknowledgmentContended is a test seam. It runs when the lock of the
	// Display is held at the moment the section tries to take it, so the
	// section waits.
	acknowledgmentContended func(displayID int64)
}

// New creates one process-local Display stream.
func New(streamID string, queueCapacity int) (*Hub, error) {
	if streamID == "" {
		return nil, errors.New("display stream ID is required")
	}
	if queueCapacity <= 0 {
		return nil, errors.New("display stream queue capacity must be positive")
	}
	hub := &Hub{
		streamID: streamID, queueCapacity: queueCapacity,
		subscribers: make(map[uint64]subscriber),
		ledger:      make(map[int64]*acknowledgmentRecord),
	}
	if _, err := rand.Read(hub.proofKey[:]); err != nil {
		return nil, errors.Join(errors.New("generate Display acknowledgment proof key"), err)
	}
	return hub, nil
}

// NewProcess creates a stream identity that changes across process restarts.
func NewProcess(queueCapacity int) (*Hub, error) {
	var entropy [processStreamIDBytes]byte
	if _, err := rand.Read(entropy[:]); err != nil {
		return nil, errors.Join(errors.New("generate Display stream ID"), err)
	}
	return New(hex.EncodeToString(entropy[:]), queueCapacity)
}

// Cursor returns the current stream position.
func (hub *Hub) Cursor() Cursor {
	hub.mu.Lock()
	defer hub.mu.Unlock()
	return Cursor{StreamID: hub.streamID, Position: hub.position}
}

// SubscriberCount returns the current bounded live-consumer count.
func (hub *Hub) SubscriberCount() int {
	hub.mu.Lock()
	defer hub.mu.Unlock()
	return len(hub.subscribers)
}

// DisplayCount returns the number of distinct connected Display identities.
func (hub *Hub) DisplayCount() int {
	hub.mu.Lock()
	defer hub.mu.Unlock()
	identities := make(map[int64]struct{}, len(hub.subscribers))
	for _, subscriber := range hub.subscribers {
		if subscriber.displayID > 0 {
			identities[subscriber.displayID] = struct{}{}
		}
	}
	return len(identities)
}

// Publish advances the stream and drops subscribers whose queue is full.
func (hub *Hub) Publish() Cursor {
	hub.mu.Lock()
	defer hub.mu.Unlock()
	hub.position++
	cursor := Cursor{StreamID: hub.streamID, Position: hub.position}
	for id, subscriber := range hub.subscribers {
		select {
		case subscriber.notifications <- cursor:
		default:
			delete(hub.subscribers, id)
			close(subscriber.notifications)
		}
	}
	return cursor
}

// Notify publishes one invalidation without exposing cursor management.
func (hub *Hub) Notify() {
	hub.Publish()
}

// Subscribe starts after a complete snapshot cursor and bridges any observed gap.
func (hub *Hub) Subscribe(after uint64) *Subscription {
	return hub.subscribe(after, 0)
}

// SubscribeDisplay starts a subscription attributed to one Display identity.
func (hub *Hub) SubscribeDisplay(after uint64, displayID int64) *Subscription {
	return hub.subscribe(after, displayID)
}

func (hub *Hub) subscribe(after uint64, displayID int64) *Subscription {
	hub.mu.Lock()
	defer hub.mu.Unlock()
	hub.nextID++
	id := hub.nextID
	notifications := make(chan Cursor, hub.queueCapacity)
	hub.subscribers[id] = subscriber{
		notifications: notifications,
		displayID:     displayID,
	}
	if hub.position > after {
		notifications <- Cursor{StreamID: hub.streamID, Position: hub.position}
	}
	return &Subscription{
		Notifications: notifications,
		close: func() {
			hub.mu.Lock()
			defer hub.mu.Unlock()
			if subscriber, ok := hub.subscribers[id]; ok {
				delete(hub.subscribers, id)
				close(subscriber.notifications)
			}
		},
	}
}
