# Render Display frames on the server

Status: accepted, not yet implemented.
Amends ADR-0006, ADR-0039 and ADR-0048.

The server renders each Display frame with templ, and the Display client inserts that markup.
The Display client no longer builds View markup from snapshot data.

Two renderers exist today.
The templ Display page renders a frame, and the JavaScript client then replaces it with markup that the client builds from the JSON snapshot.
Viewers see only the output of the client.
The two have drifted: the client omits the class that keeps line breaks in Override text.
The Display client is 1,220 lines of JavaScript, against about 250 lines of templ for the same Views.
Each change to a View must be made twice.

## Guarantee

One renderer produces what a Display shows, and Theme Preview uses the same renderer, without the ambient effects that ADR 0060 excludes.
A change to a View is made in one template.
The Display client keeps its transport, reconnection, clock synchronization to server time, timers and progress, rotation, acknowledgment, and the connection-state indicator.
A Display keeps the last valid frame on screen while it is disconnected and when a new frame fails to load, as ADR 0048 requires.

A Display learns of a change from the event stream, which carries only a bounded notice, and then requests its frame.
The frame request authenticates the enrolled Display and is scoped to it, so one Display never receives the frame of another.
A frame response holds the markup for the main content and the overlays, the protocol and asset versions, a markup contract version, a frame identity, the stream position, the server time, the time of the next refresh, and the acknowledgment proof.

The frame identity is separate from the stream position, because the content can change with no write.
It orders frames, and it names the effective Theme Revision.
The client drops a response that is older than the frame on screen.
The time of the next refresh covers each boundary that changes the frame with no write: a Forecast End, a change of Event day, and the expiry of an Override.
The client requests a new frame at that time from its synchronized clock, with or without the event stream.

The client installs the main content and the overlays together, and acknowledges a frame only after it is on screen.
The acknowledgment proof is signed and binds the Display and the frame identity.
The markup contract version changes when the markup that the client binds to changes, and a client with another version reloads under the rules of ADR 0048.
The markup gives each clock, timer, progress bar, and threshold as data attributes with absolute times, and the client binds them on the first frame and on each later one.
A frame that is equivalent to the frame on screen does not restart rotation: each rotating page has a stable identity, and the client keeps the time that remains.

## Not promised

A disconnected Display does not compute new content.
It shows the last frame, with clocks and timers that continue from the synchronized time.
Beamers does not offer a renderer-neutral JSON snapshot for other clients.

## Limits

A Display that is disconnected across a time boundary shows the frame from before that boundary until it connects again.
The frame endpoints replace the snapshot and acknowledgment RPCs of the Display, so this work comes before the Display part of ADR 0062.
