package displays

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"hash/fnv"
	"strings"
	"time"

	"github.com/dotwaffle/beamers/internal/displaystream"
	"github.com/dotwaffle/beamers/internal/displayviews"
	"github.com/dotwaffle/beamers/internal/events"
	"github.com/dotwaffle/beamers/internal/systemactor"
)

// MarkupContractVersion names the bind attributes of the frame markup and
// their value grammar. A change to a bind attribute needs a new version and a
// new binding contract file in testdata/binding-contract.
const MarkupContractVersion = "beamers.display.markup.v1"

const (
	// captureLockSlots is the number of per-Display capture locks. A
	// credential hash selects one slot, so an unknown credential allocates
	// nothing and two Displays rarely share a slot.
	captureLockSlots = 256
	// proofLifetime bounds the validity of an acknowledgment proof. It is
	// longer than the frame fetch timeout plus the refresh interval.
	proofLifetime = 30 * time.Second
)

// Seam points of a frame capture, for tests that order concurrent captures.
const (
	frameSeamQueued    = "capture-queued"
	frameSeamContended = "capture-contended"
	frameSeamTicketed  = "capture-ticketed"
)

// FrameTickets issues the ticket of each frame capture. The Display stream
// hub implements it.
type FrameTickets interface {
	FrameTicket() displaystream.FrameTicket
}

// Frame is one rendered Display frame and the facts its acknowledgment
// proof binds.
type Frame struct {
	Ticket displaystream.FrameTicket
	// Snapshot is the projection that the frame renders. Its At is the
	// projection instant, and its ServerTime is the request midpoint for
	// clock synchronization.
	Snapshot Snapshot
	// NextRefreshAt is the earliest instant after At at which the unbound
	// markup can change with no write. It is zero when no such instant
	// exists.
	NextRefreshAt time.Time
	// Digest is the base64url SHA-256 of the unbound main markup, a zero
	// byte, and the unbound overlay markup. Equal digests mean equivalent
	// frames.
	Digest   string
	Main     string
	Overlays string
	// Proof is the acknowledgment proof state without the protocol and
	// asset versions and the epoch. The server adds them when it signs.
	Proof displaystream.ProofState
}

// Frame captures and renders the current frame of the Display that the
// credential names. Captures of one Display are serialized, so a higher
// frame sequence always comes from a later projection instant and a later
// store snapshot. Projection and rendering run after the capture lock is
// released.
func (service *Service) Frame(ctx context.Context, credential string, tickets FrameTickets) (Frame, error) {
	if !validDisplayToken(credential) {
		return Frame{}, ErrDisplayAuthentication
	}
	if tickets == nil {
		return Frame{}, errors.New("display frame tickets are required")
	}
	ctx = systemactor.NewContext(ctx, systemactor.Display)
	captured, ticket, at, err := service.captureFrame(ctx, digest(credential), tickets)
	if err != nil {
		return Frame{}, err
	}
	snapshot, err := project(captured, at)
	if err != nil {
		return Frame{}, err
	}
	frame, err := renderFrame(ctx, snapshot)
	if err != nil {
		return Frame{}, err
	}
	frame.Ticket = ticket
	completedAt := service.now().UTC()
	frame.Snapshot.ServerTime = at.Add(completedAt.Sub(at) / 2)
	frame.Proof = frameProof(frame)
	return frame, nil
}

// captureFrame takes the frame ticket, the projection instant and the
// captured state under the capture lock of one Display.
func (service *Service) captureFrame(
	ctx context.Context,
	credentialHash string,
	tickets FrameTickets,
) (capturedState, displaystream.FrameTicket, time.Time, error) {
	var (
		captured capturedState
		ticket   displaystream.FrameTicket
		at       time.Time
	)
	err := service.withCaptureLock(ctx, credentialHash, func() error {
		ticket = tickets.FrameTicket()
		service.frameSeam(ctx, frameSeamTicketed)
		at = service.now().UTC()
		var captureErr error
		captured, captureErr = service.capture(ctx, credentialHash, at)
		return captureErr
	})
	if err != nil {
		return capturedState{}, displaystream.FrameTicket{}, time.Time{}, err
	}
	return captured, ticket, at, nil
}

// withCaptureLock runs fn under the capture lock of one Display. Every
// capture takes it, because each capture can write the degraded snapshot
// cache. Under the lock, a later write always comes from a later store
// read, so the cache never goes back to an older Assignment. When another
// capture holds the lock, the frameSeamContended seam runs before the wait.
func (service *Service) withCaptureLock(ctx context.Context, credentialHash string, fn func() error) error {
	lock := service.captureLocks[captureSlot(credentialHash)]
	if lock == nil {
		return errors.New("display capture locks are not initialized")
	}
	service.frameSeam(ctx, frameSeamQueued)
	select {
	case lock <- struct{}{}:
	default:
		service.frameSeam(ctx, frameSeamContended)
		select {
		case lock <- struct{}{}:
		case <-ctx.Done():
			return context.Cause(ctx)
		}
	}
	defer func() { <-lock }()
	return fn()
}

func (service *Service) frameSeam(ctx context.Context, point string) {
	if service.frameHook != nil {
		service.frameHook(ctx, point)
	}
}

func newCaptureLocks() [captureLockSlots]chan struct{} {
	var locks [captureLockSlots]chan struct{}
	for index := range locks {
		locks[index] = make(chan struct{}, 1)
	}
	return locks
}

func captureSlot(credentialHash string) int {
	hashed := fnv.New32a()
	_, _ = hashed.Write([]byte(credentialHash))
	return int(hashed.Sum32() % captureLockSlots)
}

// renderFrame renders the unbound frame of one projection, its digest and
// its next refresh instant.
func renderFrame(ctx context.Context, snapshot Snapshot) (Frame, error) {
	var main, overlays strings.Builder
	//nolint:contextcheck // Render passes ctx to the templ components.
	if err := FrameMain(snapshot, time.Time{}).Render(ctx, &main); err != nil {
		return Frame{}, errors.Join(errors.New("render Display frame"), err)
	}
	//nolint:contextcheck // Render passes ctx to the templ components.
	if err := FrameOverlays(snapshot).Render(ctx, &overlays); err != nil {
		return Frame{}, errors.Join(errors.New("render Display frame overlays"), err)
	}
	next, err := nextBoundary(snapshot)
	if err != nil {
		return Frame{}, errors.Join(errors.New("find the next Display frame boundary"), err)
	}
	return Frame{
		Snapshot: snapshot, NextRefreshAt: next,
		Digest: frameDigest(main.String(), overlays.String()),
		Main:   main.String(), Overlays: overlays.String(),
	}, nil
}

// frameDigest identifies the content of a frame. The zero byte separates the
// parts, because neither holds one.
func frameDigest(main, overlays string) string {
	hashed := sha256.New()
	_, _ = hashed.Write([]byte(main))
	_, _ = hashed.Write([]byte{0})
	_, _ = hashed.Write([]byte(overlays))
	return base64.RawURLEncoding.EncodeToString(hashed.Sum(nil))
}

// frameProof is the proof state of a frame. The proof is valid for at most
// proofLifetime, and never past the next refresh, when the content goes out
// of date.
func frameProof(frame Frame) displaystream.ProofState {
	snapshot := frame.Snapshot
	validUntil := snapshot.At.Add(proofLifetime)
	if !frame.NextRefreshAt.IsZero() && frame.NextRefreshAt.Before(validUntil) {
		validUntil = frame.NextRefreshAt
	}
	state := displaystream.ProofState{
		DisplayID:                 int64(snapshot.Display.ID),
		MarkupVersion:             MarkupContractVersion,
		StreamID:                  frame.Ticket.StreamID,
		StreamPosition:            frame.Ticket.Position,
		FrameSequence:             frame.Ticket.Sequence,
		FrameDigest:               frame.Digest,
		InstallationThemeRevision: int64(snapshot.Theme.Installation),
		EventThemeRevision:        int64(snapshot.Theme.Event),
		ActiveEventID:             int64(snapshot.ActiveEventID),
		ActivationGeneration:      int64(snapshot.ActivationGeneration),
		PublishedRevision:         int64(snapshot.PublishedRevision),
		Standby:                   snapshot.Standby,
		IssuedAt:                  snapshot.At,
		ValidUntil:                validUntil,
		NextRefreshAt:             frame.NextRefreshAt,
	}
	state.StageMessageID, state.StageMessageRevision = overrideIdentity(snapshot.StageMessage)
	state.TechnicalDifficultiesID, state.TechnicalDifficultiesRevision =
		overrideIdentity(snapshot.TechnicalDifficulties)
	state.UrgentNoticeID, state.UrgentNoticeRevision = overrideIdentity(snapshot.UrgentNotice)
	state.EmergencyAlertID, state.EmergencyAlertRevision = overrideIdentity(snapshot.EmergencyAlert)
	return state
}

func overrideIdentity(found *DisplayOverride) (id, revision int64) {
	if found == nil {
		return 0, 0
	}
	return int64(found.ID), int64(found.Revision)
}

// nextBoundary returns the earliest instant strictly after the projection
// instant at which the unbound markup can change with no write. Its
// candidates come only from inputs that the View renders for this Display:
//
//   - the Forecast End of each selected Session, on a Layout with a Session
//     widget;
//   - the next Event Day Boundary, on a Layout with a Timeline;
//   - the expiry of each selected timed Override.
//
// An extra candidate gives an equivalent frame, so a superset is safe. A
// zero result means that no boundary exists.
func nextBoundary(snapshot Snapshot) (time.Time, error) {
	at := snapshot.At
	var next time.Time
	consider := func(candidate time.Time) {
		if candidate.After(at) && (next.IsZero() || candidate.Before(next)) {
			next = candidate
		}
	}
	for _, found := range []*DisplayOverride{
		snapshot.StageMessage, snapshot.TechnicalDifficulties,
		snapshot.UrgentNotice, snapshot.EmergencyAlert,
	} {
		if found != nil && !found.UntilCleared {
			consider(found.ExpiresAt)
		}
	}
	sessionWidget, timeline := layoutWidgets(snapshot.Composition.Layout)
	if sessionWidget {
		for _, session := range snapshot.Sessions {
			consider(session.ForecastEnd)
		}
	}
	// Timeline day sections come from the selected Sessions, so without a
	// Session no now-line exists.
	if timeline && len(snapshot.Sessions) > 0 {
		dayBoundary, err := nextEventDayBoundary(at, snapshot.EventTimezone, snapshot.EventDayBoundary)
		if err != nil {
			return time.Time{}, err
		}
		consider(dayBoundary)
	}
	return next, nil
}

// layoutWidgets reports whether a Layout shows Sessions and whether it shows
// a Timeline.
func layoutWidgets(layout displayviews.Layout) (sessionWidget, timeline bool) {
	for _, region := range layout.Regions {
		switch region.Widget {
		case displayviews.WidgetNowNext, displayviews.WidgetRotation:
			sessionWidget = true
		case displayviews.WidgetTimeline:
			sessionWidget, timeline = true, true
		}
	}
	return sessionWidget, timeline
}

// nextEventDayBoundary returns the first Event Day Boundary strictly after
// at, in the Event timezone. It is the boundary of the local date of at when
// at is before that boundary, and otherwise the boundary of the next date.
func nextEventDayBoundary(at time.Time, timezone, boundary string) (time.Time, error) {
	zone := time.UTC
	if timezone != "" {
		var err error
		zone, err = time.LoadLocation(timezone)
		if err != nil {
			return time.Time{}, err
		}
	}
	local := at.In(zone)
	var next time.Time
	for _, days := range []int{0, 1} {
		candidate, err := events.ResolveDayBoundary(local.AddDate(0, 0, days), zone, boundary)
		if err != nil {
			return time.Time{}, err
		}
		if candidate.After(at) && (next.IsZero() || candidate.Before(next)) {
			next = candidate
		}
	}
	return next, nil
}
