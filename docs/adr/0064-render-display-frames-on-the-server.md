# Render Display frames on the server

Status: accepted, implemented.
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

## Implementation status

The server renders each frame with the templ components of the Display page.
The Display client no longer builds View markup.
It installs the main content and the overlays of a frame, binds clocks, timers, progress bars, thresholds, and rotation from data attributes, and acknowledges the frame after it is on screen.

`GET /display/frame` returns the frame as JSON with `Cache-Control: no-store`.
It holds every field that "Guarantee" names.
`POST /display/acknowledgment` accepts the acknowledgment proof, the clock offset and uncertainty, and the renderer state.
Both routes authenticate the Display with its credential cookie, which has the path `/display`.
The markup contract version is `beamers.display.markup.v1`.

The frame identity holds a stream, a sequence, a digest of the markup, and the Installation and Event Theme Revisions.
The time of the next refresh is the earliest of an Override expiry, a Forecast End of a Session that a Widget shows, and the Event day boundary of a Timeline.

The snapshot and acknowledgment RPCs of the Display are removed from the server, and their paths return 404.
Issue #261 removed the Protocol Buffer source and the generated code of the Display service.

Theme Preview renders each Display variant at `GET /backstage/events/{eventID}/theme/display-preview`, with fixed sample content and no script.
The previewed Theme replaces the built-in Theme after composition, so a Draft with contrast findings still previews.
Only a successful preview response permits framing by the same origin.
The Event Theme page shows it in an `iframe` with `sandbox="allow-same-origin"`.

During a Restore, an upgrade, and a shutdown, `/display/frame` and `/display/acknowledgment` answer 503 with the `X-Beamers-Maintenance` header and the JSON error form with the code `maintenance`.
During an upgrade, `/display` and `/display/events` answer 503 with the same header.
The shutdown drain refuses frame requests with shutdown maintenance.
The client treats each maintenance kind as maintenance: it keeps the frame and shows Stale.
Stale stays across retries, the preflight, and the acknowledgment until a valid frame with status 200, a refused credential, or a preflight that names the available versions.
Such an answer clears Stale only when no maintenance answer arrived after its request started.
While Stale stays, a renderer failure or an invalid frame does not show Disconnected, and the client does not reload.

While storage is degraded, a frame request is never refused for its content.
The frame shows the cached state of the Display without the Overrides that have expired, and names the next cached expiry as its next refresh.
A clear of an Emergency Alert while storage is degraded removes that alert from every cached state, so no later degraded alert brings it back.
When the Theme lookup fails while storage is degraded, the frame uses the last Theme that the Display got for the same Event and variant, or else the built-in Theme.
A Display without a cached state gets 503 `display_frame_unavailable`.
Every capture of a Display state takes the capture lock of that Display, also the captures of the entry document and the event stream, so the degraded cache never goes back to an older Assignment.

An acknowledgment reads the clock inside its section: its expiry and its AppliedAt come from the time it records.
An expired or equal proof can still report an unstable renderer, which records the renderer health and does not renew AppliedAt.
The Crew list shows a Display as lagging from the next refresh of its acknowledged frame until a fresh acknowledgment.
That boundary is kept in process memory, so after a restart the delivery state follows only the stored acknowledgment until the next fresh acknowledgment.
The stored acknowledgment and the content boundary in memory are not published or read as one record, so the Crew list can show a wrong delivery state for a moment around an acknowledgment.
The next read of the Crew list corrects it.
The client keeps at most one acknowledgment request in flight, aborts it after 5 seconds, and sends only the newest waiting proof after it.
It reports a clock offset beyond 24 hours as 24 hours, so the acknowledgment records and Crew sees the excessive skew.

Acknowledgments of different Displays commit together, so many acknowledgments cost one fsync.
An acknowledgment that arrives while no batch commits starts a batch at once.
The acknowledgments that arrive during a commit join the next batch.
One writer transaction holds at most 64 acknowledgments.
Each acknowledgment runs in its own savepoint, so a refused acknowledgment does not fail the others of its batch.
The server answers 204 only after the batch of the acknowledgment committed, so an acknowledgment with status 204 is durable.
A request that ends before its acknowledgment joins a batch gets an error, and nothing is stored.
Once the acknowledgment is in a batch, the request gets the outcome of the batch, so the acknowledgment ledger advances exactly when the store recorded the frame.
