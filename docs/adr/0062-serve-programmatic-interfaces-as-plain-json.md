# Serve programmatic interfaces as plain JSON

Status: draft, not yet implemented.
The owner made the decision.
The guarantee, the limits and the open points await review.
Supersedes ADR-0037.

Beamers stops using ConnectRPC and Protocol Buffer contracts.
The browser modules that need a programmatic interface call plain HTTP handlers that read and write JSON.
Server-rendered HTML handlers continue to call the application services directly.

ADR 0037 expected programmatic clients.
At the time of this decision the eight Connect services expose 70 RPCs, and first-party JavaScript calls nine of them: two for Displays and seven for Program control.
Tests and the capacity generator are the only callers of the other 61.
Each command also has a second adapter for its HTML form.
The contracts cost 2,076 lines of Protocol Buffer source, about 23,600 generated lines, and about 5,500 lines of handwritten handlers and interceptors.
No installation exists, so no external client depends on the contracts.

## Guarantee

Each JSON handler applies the same controls that the Connect interceptors applied: an authenticated viewer context, a request ID, input validation, a request-size limit, a deadline, and same-origin protection.
Commands keep their idempotency and expected-revision values.
Authorization stays at the store boundary, as ADR 0059 and ADR 0061 decide.
An error response carries a stable machine-readable code and no internal error text.

## Not promised

Beamers does not promise a versioned public API, generated clients, gRPC, or gRPC-Web.
A future external consumer needs a new decision.

## Limits

A live action that has only an RPC today has no interface after the removal until it gets a browser control.
Those actions include Result Reveal, Pull Forward, Live Detail Correction, Session Deletion, and Draft discard.
The removal must not land before each such action has a browser control or an explicit decision to drop it.
The tests and the capacity generator that call RPCs must move to the HTML and JSON interfaces.

## Open points

- The JSON shape of the Display snapshot depends on ADR 0064.
- The order of work: add the missing browser controls first, or remove unused RPCs first.
