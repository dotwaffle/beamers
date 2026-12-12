package displays

import (
	"context"
	"strings"
	"time"

	"github.com/a-h/templ"
)

// entryFrameAttributes names the frame that the entry document shows. The
// client compares this digest with the digest of its first frame, and keeps
// the entry main when they are equal. Only a bound render is an entry
// document, so an unbound frame does not carry the attribute and its digest
// does not depend on itself.
func entryFrameAttributes(ctx context.Context, snapshot Snapshot, bindAt time.Time) templ.Attributes {
	if bindAt.IsZero() {
		return nil
	}
	digest, err := unboundFrameDigest(ctx, snapshot)
	if err != nil {
		return nil
	}
	return templ.Attributes{"data-frame-digest": digest}
}

// unboundFrameDigest is the digest of the frame that the server sends for
// the snapshot.
func unboundFrameDigest(ctx context.Context, snapshot Snapshot) (string, error) {
	var main, overlays strings.Builder
	//nolint:contextcheck // Render passes ctx to the templ components.
	if err := FrameMain(snapshot, time.Time{}).Render(ctx, &main); err != nil {
		return "", err
	}
	//nolint:contextcheck // Render passes ctx to the templ components.
	if err := FrameOverlays(snapshot).Render(ctx, &overlays); err != nil {
		return "", err
	}
	return frameDigest(main.String(), overlays.String()), nil
}
