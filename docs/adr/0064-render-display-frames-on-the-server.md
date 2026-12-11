# Render Display frames on the server

Status: draft, not yet implemented.
The owner made the decision.
The guarantee, the limits and the open points await review.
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

One renderer produces what a Display shows.
A change to a View is made in one template.
The Display client keeps its transport, reconnection, clock synchronization to server time, timers and progress, rotation, acknowledgment, and the connection-state indicator.
A Display keeps the last frame on screen while it is disconnected, as ADR 0048 requires.

## Not promised

A disconnected Display does not compute new content.
It shows the last frame, with clocks and timers that continue from the synchronized time.
Beamers does not offer a renderer-neutral JSON snapshot for other clients.

## Limits

A frame that depends on the time of day, such as which Session is next, changes only when the server sends a new frame.
The server must send a frame when such a boundary passes, not only when data changes.
Theme Preview can then render real frames, which ADR 0056 asks for.

## Open points

- Whether the frame arrives over the existing event stream or a separate request.
- How the client updates clocks and timers inside server-rendered markup.
