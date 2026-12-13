# Serve programmatic interfaces as plain JSON

Status: accepted, implemented.
Supersedes ADR-0037.
Amends ADR-0035 and ADR-0038.

Beamers stops using ConnectRPC and Protocol Buffer contracts.
The browser modules that need a programmatic interface call plain HTTP handlers that read and write JSON.
Server-rendered HTML handlers continue to call the application services directly.

ADR 0037 expected programmatic clients.
At the time of this decision the eight Connect services expose 70 RPCs, and first-party JavaScript calls nine of them: two for Displays and seven for Program control.
Tests and the capacity generator are the only callers of the other 61.
Many commands also have a second adapter for an HTML form, and some have only the RPC.
The contracts cost 2,076 lines of Protocol Buffer source, about 23,600 generated lines, and about 5,500 lines of handwritten handlers and interceptors.
No installation exists, so no external client depends on the contracts.

## Guarantee

Each of the 70 RPCs gets a recorded disposition before any deletion: a browser control, a JSON handler for a browser module, or a query that an HTML page already covers.
No action is dropped.
An action that has only an RPC keeps that RPC until its browser control works and has behavior tests.
Those actions include the Result actions (Reveal, Replay, and both Skip variants), Pull Forward, Live Detail Correction, Session Deletion, Draft discard and Draft Revert, and Public Schedule Baseline Preview and Capture.

One middleware serves each JSON route.
It sets the request ID, authenticates the caller, decodes strictly, limits the request size, sets a deadline, checks the origin, and checks the client build.
A route for a browser module authenticates an Account viewer.
A Display route authenticates an enrolled Display and sits under the Display path, as ADR 0064 describes.
Each error, including one that the middleware raises before the handler runs, has one JSON form with a stable machine-readable code and no internal error text.
The reload-required and stale-state answers of ADR 0028 and ADR 0048 keep their meaning.
A client repeats a command with the same idempotency key after an uncertain result, and does not discard it.

Commands keep their idempotency and expected-revision values.
Authorization stays at the store boundary, as ADR 0059 and ADR 0061 decide.
Server-sent events stay as ADR 0038 decides, and JSON handlers take the commands, the Display acknowledgment, and the Display frame that ADR 0038 gave to Connect.
One HTTP instrumentation path traces each route, in place of the Connect instrumentation that ADR 0035 names.

## Not promised

Beamers does not promise a versioned public API, generated clients, gRPC, or gRPC-Web.
A future external consumer needs a new decision.

## Limits

The tests and the capacity generator that call RPCs must move to the HTML and JSON interfaces.
The Display RPCs go only after ADR 0064 lands, so no JSON snapshot handler is written and then replaced.
The contracts, the generated code, and the Connect dependencies are deleted last.

## Implementation status

Issue #260 recorded a disposition for each of the 70 RPCs in `docs/research/connect-rpc-disposition.md`.
Issue #261 moved the tests and the capacity generator to the HTML and JSON interfaces.
Then it removed the Connect handlers, the Connect route layer, the Protocol Buffer source, the generated code, and buf.
It also removed the Connect dependencies `connectrpc.com/connect` and `connectrpc.com/otelconnect`, and the protoc plugins.

No route serves an old procedure path.
The path answers 404, and a browser gets the HTML recovery page.

An `otelhttp` handler wraps the private listener and the public listener, and traces every request on them.
The HTTP server on the host Unix socket has no `otelhttp` handler.
The `rpc.server.*` metrics and the span names of the procedures stopped.
A form route reports under the `http.server.*` metrics and the span name of its listener.

The read gates are narrower than the RPC gates were:

- Observers, and Administrators without an Event role, cannot read the Competition, its Start Preflight, or its Entry Order preview.
  The Entries page needs a Producer, or an Operator whose scope covers the Session.
- Crew members who are not Producers cannot read the Publish Preview, the import previews, or the Planning view of the Crew Rundown.
  The Planning page is for Producers only.
  The Sessions page still gives them a reduced Crew Rundown.
