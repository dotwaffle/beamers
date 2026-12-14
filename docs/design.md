# Beamers design

## Status and authority

This document records the shared product and system design for Beamers version one.
It is the overview from which implementation planning may proceed.

The [domain glossary](../GLOSSARY.md) defines the project's accepted language.
The [architecture decision records](#decision-index) preserve the detailed decisions and their rationale.
If this overview is ambiguous, use the glossary for terminology and the relevant ADR for behavior.

## Product overview

Beamers is a venue-local application for operating a live Event and communicating its actual state.
It owns the authoritative Rundown after optional one-way import, rather than displaying a timetable owned elsewhere.

Crew Members use it to publish a Schedule, progress Sessions, adjust live timing, control stage and Competition output, issue temporary Overrides, collect account-bound file submissions, and release reviewed results.
Attendees browse the public Frontend without an Account.
Signing in adds Favorite Sessions, Competition Entry submission, voting when eligible, and an authorized Backstage section for Crew Members.
Speakers receive a Stage Timer and discreet Stage Messages.

The central promise is that every surface reflects what the crew says is happening now.
A Session does not become Live or Ended only because its Planned Time has passed.
An authorized Crew Member normally makes that transition explicitly, and the committed state then reaches all relevant surfaces.

The service remains useful on an isolated venue network without internet access.
One venue-local process and SQLite database are the live authority for one Active Event.
Displays render locally in browsers and recover automatically from interrupted connectivity.

## Version-one outcomes

Version one must provide:

- An authoritative multi-Lane Rundown with Draft, selective Publish, and CSV or iCalendar import.
- Public and Crew-only Schedule views whose current state follows live operation.
- Explicit Session start, timing adjustment, End Now, cancellation, reinstatement, and optional Pull Forward controls.
- Event Overview, Location Signage, Stage Timer, Competition Output, Timeline, Crew Overview, and Standby Views.
- Inputless Display Enrollment, Event-specific Assignment, grouped targeting, and automatic recovery.
- Emergency Alert, Urgent Notice, Stage Message, and Technical Difficulties Overrides.
- Competition submission, review, ordering, Preview, Take, replay, deferral, and resolution workflows.
- Optional self-registration, multiple Credentials, Favorite Sessions, account-bound Competition Entry submission, and Event-scoped Voting Eligibility.
- Account-bound Presentation and Entry uploads with immutable Attachment Versions, Final and Primary selection, release controls, and deadlines.
- Explicit Competition Voting Windows, configurable Voting Methods, private Ballots, immutable Voting Tallies, and Producer-reviewed Results Drafts.
- Crew-managed Competition results, Awards, Prizegiving sequences, deterministic reveal methods, and public HTML, `results.txt`, and JSON publication.
- One responsive browser shell for public, Account, Crew, and administration workflows.
- Event-scoped roles and capabilities, durable command receipts, and lifetime Audit Entries.
- Versioned Installation and Event Themes with an accessible neutral base, bundled Demoscene and Conference Presets, and reduced-effects behavior.
- Backup, restore, migration, diagnostics, telemetry, and tested shutdown and upgrade behavior.

### Explicitly deferred

Version one does not include:

- Automatic Session progression as the default; optional per-Session start or end automation is future work.
- Bidirectional schedule synchronization or dedicated pretalx and frab integrations.
- Generic file sharing, a WebDAV or copyparty-facing download Interface, or external write access to canonical Attachments.
- General Presentation proposals or a call-for-presentations review workflow.
- Arbitrary HTML, CSS, JavaScript, or uploaded font files in Themes.
- A visual Layout or slide-template editor, portrait-specific Layouts, or arbitrary aspect-ratio guarantees.
- A Location Signage Live Feed, centrally rendered broadcast video output, or external recording, streaming, lighting, and webhook integrations.
- GraphQL, Datastar, NATS, or WebSocket delivery without a concrete consumer that justifies them.
- Automatic failover, multiple active services, automatic replica promotion, or an authoritative read replica.
- Automatic update discovery or installation.
- A supported Linux ARM64 server build, a tested Kubernetes deployment profile, or a supported Fly.io profile.

A dedicated Chromecast receiver is a version-one stretch goal.
Its absence does not block version-one acceptance, but if it ships it must pass its release tests.

## Domain model

### Event structure

An Event has one authoritative Rundown.
The Rundown contains one or more Lanes, each bound to exactly one Location and able to progress independently.
A Track is only a thematic grouping and never controls timing.

An installation may store past, current, and future Events but designates exactly one Active Event for live commands and Display output.
Activation Preflight blocks invalid Published structure and warns about operational incompleteness.
Display Assignment remains Event-specific and is never silently inherited from the previously Active Event.
Public Event Listing is a separate Producer-controlled designation.
The root page lists public Events and features the Active Event when it is public.
Each Event uses a current Event Slug in its public URL.
Renaming retains the previous slug as an Event Slug Alias until an Administrator explicitly prunes it.

A Session is the unit of planned live content.
Initial Session types include Presentation, Competition, Break, Activity, Ceremony, Performance, and Hold.
A Session may belong to multiple Lanes as one Shared Session, allowing lunch, ceremonies, or other synchronized content to span Locations without creating divergent copies.

A Slot is a planned time envelope, not the content placed within it.
The attendee-facing projection of relevant Rundown information is always called the Schedule.

### Independent Session state axes

Session state is deliberately not one overloaded status:

| Axis | Values | Purpose |
| --- | --- | --- |
| Structural | Draft or Published | Whether planned structure is authoritative for live operation. |
| Audience Visibility | Public or Crew Only | Whether attendee-facing surfaces may disclose the Session. |
| Lifecycle | Scheduled, Live, Ended, or Canceled | What is happening operationally. |

Published Sessions are retained rather than deleted.
A never-Published, unreferenced Draft Session may be deleted.
A Canceled Session can later be reinstated and rescheduled without losing metadata or prior Session Runs.

Each execution attempt creates a Session Run.
Its Run Snapshot preserves the exact published context used at start, while immutable Run Amendments can correct descriptive details without rewriting history.

### Time model

Every Session can have four distinct time layers:

- Planned Time records the original intended start and end.
- Forecast Time records the current operational expectation after adjustments.
- Communicated Time records the last Forecast Time shown publicly.
- Actual Time records when a Session Run really started and ended.

Crew surfaces may show all relevant layers.
Public surfaces avoid distracting precision: for a Session planned to last more than ten minutes, an Actual start or end within two minutes of its Communicated Time is presented as on time.

Each Event has one IANA timezone, an Event Locale, and a configurable Event Day Boundary.
Ambiguous daylight-saving local times explicitly select the earlier or later occurrence.
Nonexistent times and Event Day Boundaries resolve according to the documented timezone rules.
Elapsed durations and live countdowns use instants and monotonic elapsed time rather than wall-clock subtraction.

### Timing and ripple

Each Session independently selects a Timing Policy:

- Fixed End targets one resolved instant.
- Fixed Duration adds an elapsed duration to Actual Start.
- Manual End has no countdown target and shows elapsed live time.

Start and end boundaries are independently Hard or Soft.
Automatic recalculation may move or compress only Soft Boundaries and never below a Session's Minimum Duration.
The default Minimum Duration equals planned duration, so compression is opt-in.

An Adjust Target command previews all downstream effects before moving a live target.
It accepts Event-configured adjustment presets, such as ten minutes, or a custom value in either direction.
Crossing a Hard Boundary requires a prominent warning and explicit confirmation.
Reaching a target does not end the Session; the Stage Timer instead shows positive overtime.

End Now records the actual end without moving later Sessions.
Pull Forward is a separate, explicit action that may move eligible later Soft Boundaries earlier.
This preserves breaks or Shared Sessions that must resume across all Lanes at a common fixed time.

### Competition and Entry model

A Competition is a Session containing ordered Entries.
Its fixed Submission Deadline closes new Entries and updates regardless of later Forecast changes.
Crew may open a bounded, audited Reopen Window for one existing Entry.

Submission Eligibility defaults from the Event and may be overridden per Competition.
All Accounts are eligible by default.
An Event may instead require Voting Eligibility.
Changing the policy affects only new Entries and does not strand a Submitter Account that already maintains one.

An Entry has at most one Submitter Account.
Producers may create a Crew Managed Entry from a pre-submission and may later assign an existing Account.
Public credits are independent of the Submitter Account.

Entry Disposition is Pending, Included, or Rejected.
The Event decides whether new Entries default to Pending or Included.
Optional Entry Review is separate from disposition and, when required, blocks Competition start until every participating Entry's current contents have been reviewed.
It is disabled by default.
Unresolved Pending Entries also block Competition start.

Included Entries are ordered by submission order, manual order, or deterministic shuffle.
The order locks when the first Entry Slide is Taken.
Competition control always shows Previous, Current, and Next slides plus current Program Output before an operator advances.
An operator may select and replay any specific slide without changing the canonical cursor.

Defer Entry moves an Entry to a retry queue without rewriting locked order.
Ending with deferred Entries requires confirmation and marks them Not Presented with Resolution Required.
Prizegiving and relevant public release remain blocked until each is resolved, such as public inclusion, Technical Failure handling, Disqualification, or Withholding.
Technical Failure does not by itself decide judging eligibility, public visibility, or Attachment release.

Each Competition inherits a Voting Method from the Event and freezes it when its Voting Window opens.
Version one supplies Range Voting from one through five.
Once an Account casts any Vote in a Competition, every omitted votable Entry receives the neutral value three during tallying.
The Self-Vote Policy either Allows the Submitter Account's explicit Vote or substitutes the same neutral value.
Under the neutral policy, that value contributes only when the Submitter Account participates in the Competition.

A Producer explicitly opens and closes the Voting Window.
An Entry becomes votable when its first Competition Slide is Taken.
Authenticated live updates add it to eligible Ballots without requiring a refresh.
Closing creates one immutable Voting Tally.
The tally seeds a Results Draft for Producer review but never publishes Results or makes its ordering authoritative.

Rejection excludes an Entry from presentation.
Disqualification may occur after presentation, preserves true history, and is publicly visible unless a separate accepted outcome applies.
Withholding is available for a Not Presented Entry whose existence and files should remain private, such as a technical failure that may be resubmitted elsewhere.

### Attachments

Beamers owns canonical Attachment files, metadata, visibility, and integrity.
Replacing a file creates an immutable Attachment Version.

An Account may upload only for an Entry or Presentation for which it is the Submitter Account.
A Producer may upload through Backstage for any Entry or Presentation.
A sole upload becomes Primary automatically.
Preflight also marks it Final by default unless the Event's review policy requires crew approval.

File Delivery Required defaults on for Competitions and off for Presentations.
When enabled, it blocks Start until every participating Entry, or the Presentation itself, has a Final Primary Attachment.
A Presentation Submitter's upload access closes at Actual Start unless a Producer configured an earlier fixed Presentation Upload Deadline.

Multiple Attachments may each have a Final Version, but only one Attachment Version is Primary for an Entry or Presentation.
The Primary is selected by crew as the default operational file.
Uploaders are told to package artifacts into one archive when they must be delivered together.

Final Versions default to Public release eligibility.
An uploader must make a deliberate choice to keep one Crew Only, but cannot choose release timing.
Event and Competition policy releases eligible files On Live, On Ended, or on an Event Release Cue.
A Producer may apply a Release Hold independently of the uploader's eligibility choice.

### Results and Prizegiving

Each Competition has a versioned Results Draft and a Results Disposition of Pending, Publish, or No Public Results.
A Producer marks one exact revision Ready.
Any relevant change clears Ready and requires review again.

Eligible Entries receive an explicit Placed or Unplaced Result Standing.
Placements, including ties, are authoritative and are never inferred from numeric scores.
Scores may be Decimal or Duration, Public or Crew Only, Optional or Required, and Higher Wins, Lower Wins, or Informational.
Competition and Event Awards are modeled independently of Placement.

A Ceremony Session may be designated a Prizegiving.
Its explicit Results Sequence can contain Competition results, No Public Results statuses, Competition Awards promoted to separate reveals, and Event Awards.
Preflight locks the reviewed source revisions, sequence, publication order, reveal seeds, and Results Text Template revision.
An unassigned Competition can instead use a Producer-triggered Standalone Results Release after the same readiness and resolution checks.

Program Output can reveal results through Static Result, Sequential Podium, or Animated Score Bars.
Every Reveal Method reaches the same immutable result, supports Skip to Final, and has a deterministic reduced-motion fallback.
Random-looking methods store a seed so preview, rehearsal, replay, reconnect, and restart are reproducible.

Take first places an unrevealed Results Slide in Program Output.
A separate Reveal action reaches the immutable final state and, under Progressive on Reveal, publishes it.
Skip from Stage deliberately omits a Result Item from Program Output but queues its ordinary publication for ceremony completion.
Ending a Prizegiving is blocked until every Result Item has either been revealed or explicitly skipped.

Results can publish All at Cue, Progressive on Reveal, or At Ceremony End.
Progressive on Reveal is the default.
Results release and Attachment Release Policy remain independent.
The public Results Publication is produced from one immutable revision as HTML, event-level UTF-8 `results.txt`, and versioned JSON.
The application supplies a safe default text template and permits previewed Event customization, including ASCII-art decoration.
Templates use Go `text/template` against a documented immutable view model and have no filesystem, network, command, or application-service access.

Public release is monotonic.
Replaying or navigating backward cannot retract a reveal or release.
Post-release changes use a reviewed Results Correction and retain prior revisions.

## User surfaces and live operation

### Browser shell and setup

Every attendee and Crew version-one workflow is completable through one responsive browser shell.
Public Event, Schedule, and Results routes remain available without an Account.
Signing in adds My Schedule, My Entries, Voting, and Public Profile controls.
Backstage appears only for authorized Event roles and capabilities.
Installation administration appears there only for Administrators.
Small screens use a navigation drawer and larger screens use a sidebar.
Server authorization remains authoritative regardless of which links are rendered.

An unbootstrapped installation presents a setup action at the root.
The host-authorized `beamers bootstrap` command prints a one-time token.
Submitting it at `/setup` creates the first Account and Credential and removes the setup route.
Creating the first Event offers an explicit, checked-by-default action to grant that Account Producer access.

The normal root lists public Events, features the public Active Event, and exposes sign-in or Account controls.
CLI commands remain limited to host lifecycle, bootstrap, recovery, and service operation.
Browser users never need direct SQLite access or `curl`.

### Planning and publishing

CSV and iCalendar imports create or update Draft proposals only.
Import References aid duplicate detection but never become canonical Session identity or authorize an automatic overwrite.

Multiple Crew Members may edit shared Draft state using expected Draft Revisions.
A Publish Preview binds an exact selection and displays its dependencies and impact.
Publish commits that valid selection atomically; blocked or conflicting work remains in Draft.

Live commands bypass Draft because they describe current reality.
They remain revision-checked, idempotent, durable, and audited.

### Public Schedule

The responsive, unauthenticated public Schedule shows current and upcoming Public Sessions, Forecast Times, Locations, Lanes, and Tracks.
Day, Location, Lane, and Track filters use shareable URLs.
Each Public Session has a stable deep link across renaming, retiming, cancellation, and reinstatement.
A Crew Only or unknown Session returns the same generic not-found response.

The Schedule defaults to Event time and may offer attendee-local conversion without changing Event-day grouping.
It is always available on the venue network and may be exposed externally as a deployment choice.
SSE invalidation and snapshot recovery keep an open Schedule current without requiring refresh.
Cacheable complete responses remain available for first load, direct navigation, and recovery.

A signed-in Account may create Favorite Sessions.
Favorites are private and produce My Schedule only.
They expose no public counts, notifications, or operational signal.

### Accounts, submissions, and voting

Open self-registration is the default.
It requires only an Account Handle, Display Name, and Password Credential.
Registration may be closed installation-wide.
Configured identity providers may separately allow sign-in and linking while denying new Account creation.

An Account may add Password, WebAuthn, and Federated Identity Credentials and may remove its password after another Credential exists.
SceneID, PeeringDB, and generic OpenID Connect providers are the optional federated providers.
Provider configuration and client secrets are host-managed and providers are absent from the browser until configured.

Federated identities are keyed by the issuer and the exact subject.
The provider ID is metadata, so a rename of a provider ID keeps each identity.
They are never automatically linked by Account Handle, Display Name, or email.
An existing Account authenticates before linking a provider.
Otherwise an allowed provider creates a distinct Account.

Accounts generate single-use Recovery Codes.
An Administrator may issue a short-lived recovery token after offline identity verification.
That action is audited and revokes existing sessions.
Host recovery is the recovery path for the last Administrator, and for an installation in which no Administrator can sign in.
The host command `beamers admin recover` issues a Host Setup Token, and the person redeems it at `/host-setup` on the Crew Interface.
The host command `beamers admin grant` gives Administrator authority to an Account.
An Administrator can also grant and revoke Administrator authority in Backstage, after a fresh proof with a password, a passkey or security key, or a linked identity provider.
Beamers refuses to disable, or to revoke the authority of, the last Administrator who is enabled and has an active Credential.
ADR 0066 decides this.
An OpenID Connect proof needs a recent time of authentication from the provider, as ADR 0067 decides.

Profiles are private by default.
An Account may publish its Display Name and selected released Entries.
Favorites, Voting Eligibility, Ballots, Credentials, Event Grants, contact details, and audit history are never public.

Competition Entries require a signed-in Account unless a Producer creates them through Backstage.
General Presentation submission is Crew Managed in version one.
A Producer may assign one Submitter Account to an imported Presentation so that person can maintain its public details and Attachments.

Venue crew issue Voting Keys after admission verification.
A signed-in Account redeems one key once to gain Voting Eligibility for that Event.
The voter can see its own Ballot.
Crew can see eligibility, participation, completion, aggregates after close, and the resulting Voting Tally but not individual Votes.
Audit records voting lifecycle actions without recording Vote values.

### Displays and Views

A Display is an enrolled screen identity.
Enrollment persists across Events, while Assignment binds that Display to its Active Event Location and normal View.
Inputless devices may show a QR code that an authorized Crew Member scans to complete Enrollment and Assignment; manual and pre-provisioned methods remain available.

A View is composed from a Layout of named Regions and Widgets.
A Rotation Widget cycles through timed View Pages while persistent Widgets remain visible.
The built-in catalog is:

- Event Overview for multi-Lane Schedule and rotating Event information.
- Location Signage with roughly 70 percent rotating content plus persistent Location, Now/Next, and digital clock.
- Stage Timer with live target, countdown or elapsed time, overtime, Emphasis, and adjustment notices for each Live Session in the Location, and Stage Messages.
- Competition Output for Competition and Results Program Output.
- Timeline for the Event day as proportional blocks with a persistent Now/Next summary and clock.
- Crew Overview for the timing and progress of each Live Session in the Location, the next Session, and a compact Schedule, without controls.
- Standby for an enrolled but unassigned or idle Display.

Location Signage does not disclose a Crew Only Session; it shows only that the Location is unavailable and until when.
Lanes in one Location share it, so during an overrun more than one Session there can be Live.
Location Signage and Crew Overview then show each Live Session as Now, ordered by Actual Start, with its Lane name.
On Location Signage, a Crew Only Live Session keeps its place in that order, but shows only the neutral unavailable notice.
The Timeline Now/Next summary covers the whole Event, so it keeps the first two Sessions.
Version one guarantees landscape 16:9 Layouts from 720p through 4K and safe degradation on 16:10.

Displays run in borderless browser or kiosk mode, with Chromium as the reference implementation.
They render time locally from server synchronization, retain their last committed frame when disconnected, and show a slowly pulsing connection indicator to distinguish disconnection from a frozen renderer.
The server renders each Display frame with the same templates as the Display page, and the Display client inserts the markup (ADR 0064).
Reconnection requests the current frame before resuming live updates.
Crew and control Views certify the current and previous major Chromium and Firefox releases.
The public Schedule and phone-based Enrollment additionally certify current Safari.
All Crew controls support touch and keyboard.
Go WebAssembly and WASI are not version-one dependencies.
Beamers does not offer a renderer-neutral Display snapshot for other clients (ADR 0064).

### Program control

A Program Channel is a logical live presentation channel, not necessarily a video signal.
It has one Control Owner at a time and feeds one or more Views or Displays.
A Competition Output Display shows the Program Channel of one Competition or locked Ceremony in its Location.
When more than one of them is Live there, the one with the latest Actual Start wins, and the higher Session ID breaks a tie.
When none is Live, the first one in Published order wins.
The crew Displays list names the same Program Channel.
Version-one Program Items are Competition Slides, Results Slides, and Standby; Beamers is not a generic slide switcher.

Preview is crew-only.
Take durably commits Preview as Program Output before notifying Displays and does not wait for every Display acknowledgment.
Control surfaces show committed output and individual Display application status separately.

Commands carry an expected Live State Revision and stable command identity.
Stale commands are rejected with the current state, and an exact retry returns its original result rather than applying twice.
Control takeover is explicit and audited.

The Program control page reads the Program Channel and sends its commands through JSON routes under `/crew/program/{sessionID}` (ADR 0062).
Each command names the Account of the channel read that the page shows, and the server refuses a command that names a different Account.
Once a read, a stream event, or a command answer shows that another Account is signed in, the page hides the pending commands of the earlier Account and never sends them.
The page learns of a sign-in in another tab only from its next read or stream event.
A command sent before then names the earlier Account, the server refuses it before the command runs, and that refusal suspends the page.
The page promises nothing beyond that.
Each event of the Program stream (`GET /crew/program/{sessionID}/events`) names the Account that the stream is bound to.
The page closes a stream of a different Account and reads the channel again.
The server publishes a timed Result when its Reveal completes, also when no console is open.
A host pass of the server makes each such publication, and its Command Receipt and Audit Entry name the host, not an Account.
The pass counter and the pass span name each pass by an `outcome`: `published`, `replayed`, `nothing`, `not_applicable`, or `error`.
A pass whose host command ID already has a receipt is `replayed`: it commits nothing, and it records no delay and no publication log.
A channel read commits nothing.
A Result action, a Ceremony End, or a Cancel that finds a completed Result first lets the host publish it.
If the host cannot publish it, a Result action or an End fails with no receipt and can be sent again.
A Cancel then cancels and logs each completed Result that it leaves unpublished.
The channel read accepts only a same-origin request from the current client build.

### Overrides

Overrides temporarily supersede normal Views without changing the Rundown or Session state.
They target logical entities such as Displays, Display Groups, Locations, Views, or Program Channels, resolving to current consuming Displays.

The priority model is:

1. Emergency Alert: persistent, fullscreen, and safety-critical.
2. Urgent Notice: prompt operational information, as Replace or Overlay, optionally expiring.
3. Stage Message: one-way, non-queued crew Overlay with presets, emphasis, and expiry.
4. Technical Difficulties: a fullscreen wait message that does not alter timing.

Replace suppresses lower-priority content; Overlay composes over it.
Clearing an Override restores the underlying current View rather than a stale copy.
A fullscreen Replace Override covering every consumer pauses an active timed Result Reveal and its progressive publication until coverage clears or reaches its stored end.
Each write that can change coverage judges it at the time of the write, with the expiry of each covering Override (ADR 0026).

## System architecture

Beamers is a modular monolith.
One Go process owns domain rules, rendering, transport Interfaces, live distribution, and persistence so live transitions can remain transactional and easy to operate at a venue.

```text
Public browsers   Crew consoles   Displays   Offline CLI
       |                |             |           |
       +------ HTML / JSON / SSE / commands ------+
                            |
                    Transport adapters
                            |
              Command module / Query modules
                    |               |
             Domain transitions     +----> projections and snapshots
                    |
                  Ent store
                    |
       SQLite + Attachment ownership + Audit Entries
                    |
           post-commit notifications ----> SSE clients
```

### Module responsibilities

| Module | Responsibility and Interface |
| --- | --- |
| Transport adapters | Translate HTTP, SSE, and CLI inputs and outputs without owning domain transitions. |
| Command module | Provide the deep write Interface: establish identity, verify revisions and idempotency, apply rules, transact state and evidence, then notify. |
| Domain transitions | Compute deterministic timing, ripple, Competition, Results, and Override decisions from explicit state, command values, and time without I/O. |
| Query modules | Produce purpose-specific public Schedule, Crew, control, Results, and Display projections instead of generic CRUD data. |
| Identity and policy | Establish the viewer and enforce Event Grants, scopes, and capabilities at the store and command surface, where refusals become Command Receipts and Audit Entries. |
| Ent store | Contain generated entities, transactions, migrations, and direct database access; Ent types do not cross this seam. |
| Rendering | Produce complete and partial HTML with templ and render live Display behavior with small, purpose-built JavaScript modules. |
| Live distribution | Send bounded, revisioned SSE notifications and heartbeats; complete state always comes from an authorized snapshot. |
| Operations | Provide backup, restore, migration, recovery, health, diagnostics, and telemetry adapters. |

There is no generic repository Interface solely for mocking.
The concrete Ent store is tested against temporary real SQLite databases.
A clock is an explicit seam, allowing pure domain tests to control time and daylight-saving transitions.

### Web and transport choices

Server-owned HTML uses templ.
Htmx adds form, filtering, navigation, validation, partial-replacement, and SSE behavior while direct routes remain useful complete pages.
Small JavaScript modules handle clocks, Display rendering, presentation effects, and recovery behavior that is not a natural HTML exchange.
Public browsing, sign-in, submission, and Backstage forms remain usable without JavaScript where live behavior is not essential.
Voting and Displays may require JavaScript for live state.

Browser modules that need a programmatic interface call JSON routes over HTTP (ADR 0062).
Server-rendered handlers call application modules directly.

SSE carries scoped, revisioned change notifications and heartbeats to public browsers, signed-in Accounts, Displays, and Crew consoles.
Server-rendered pages and forms, and the JSON routes of the browser modules, provide complete snapshots and commands.
A Display gets its server-rendered frame from `GET /display/frame` and acknowledges it with `POST /display/acknowledgment`, both as JSON over HTTP with the Display cookie (ADR 0064).
The Program control page uses JSON routes with the Account cookie (ADR 0062).
An error on these routes has a fixed code and message, and never the text of an internal error.
A client resnapshots, and a Display requests its frame, after reconnect, a sequence gap, an Active Event change, or incompatible state.
Slow subscribers are disconnected and recover from a snapshot rather than blocking commands.

Pinned htmx, its official SSE extension, and application assets are embedded in the Go binary.
Production rendering does not depend on a CDN, Node toolchain, or internet connection.

## Data, consistency, and history

SQLite is the authoritative store.
Ent defines the persistence schema and generated access code, using `modernc.org/sqlite` so the supported server build remains CGo-free.
Committed versioned migrations, not automatic schema creation, upgrade existing databases.

Every state-changing command follows one transaction pipeline:

1. Establish actor and stable command identity.
2. Check authorization, expected revision, and prior Command Receipt.
3. Load the required authoritative state.
4. Apply deterministic domain rules.
5. Commit resulting state, Command Receipt, Audit Entry, and any outbox record atomically.
6. Notify live consumers only after commit.

All writes use one writer connection.
Read-only loads use a pool of read-only connections, so they do not wait for the writer.
The session lookup of each authenticated request is such a load.
A revocation commits on the writer before its command returns, and in WAL mode a read that starts after a commit sees that commit.
So a revoked session does not authenticate in a request that starts after the revocation returned.
One read transaction gives each lookup one snapshot, so a lookup never mixes a session with the Account state of a later commit.

Audit Entries are append-only at the application level and retained for the installation lifetime.
They identify actors, targets, actions, and outcomes but exclude credentials, secrets, and Attachment contents.
Disabled Accounts retain stable historical identity for audit and event history while private personal data is detached.
Public Entry credits remain until a Producer edits them.

SSE is not an event store and clients are not authorities.
Correctness depends on durable revisions and snapshots, not delivery of every notification.

## Identity, authorization, and network security

Every attendee and Crew Member uses an individual Account when signing in.
One Account may hold multiple independently revocable Password, WebAuthn, and Federated Identity Credentials.
An enabled Account retains at least one active Credential.
Each Account may hold at most eight active sessions; a successful login prunes inactive sessions and revokes the oldest active session first when the cap is reached.

Browser authentication uses revocable server-side sessions in `HttpOnly`, `SameSite=Lax` cookies.
HTTPS sessions also use `Secure`.
A session has one of two purposes, public or Crew, with different cookie names.
A sign-in over HTTPS, or over a transport that permits Crew access, starts a Crew session, and each other sign-in starts a public session.
A Crew route accepts only a Crew session.
A public session carries no Administrator authority and no Event Grant, and it cannot change the Credentials of an Account that holds either.
State-changing requests require CSRF protection independently of htmx or complete-page submission.

Administrator is installation-wide and does not imply Event access.
Producer, Operator, and Observer are Event roles granted through Event Grants.
Capabilities such as unreleased Results access, Override control, Lane control, Display Group control, and high-impact actions can be scoped separately.

The store and command surface are the final authorization boundary for operational entities.
Handlers and the command path resolve the acting Account and its Event Grants before store methods run, and store methods add capability checks where an action demands one.
The Ent privacy layer holds one global fail-closed rule that denies any query or mutation carrying neither a viewer identity nor an explicit store decision.

HTTPS is the default, either directly or through an explicitly trusted reverse proxy.
The Frontend and Backstage may use separate listeners so an installation can expose public and Account routes while keeping Backstage private.
An explicitly configured insecure Frontend may bind to a non-loopback interface with persistent browser and log warnings.
Password authentication remains available there, but WebAuthn is unavailable without a browser secure context and federation may be unavailable when provider policy requires HTTPS.
Demo mode enables this insecure behavior automatically and announces it.
Each Account page that a browser gets over plain HTTP shows a warning, and a non-loopback listener that serves Account routes over plain HTTP logs one at startup.
The self-signed mode serves HTTPS with a certificate from a local certificate authority that Beamers keeps in the data directory.
Beamers issues the server certificate in memory at each start and renews it there.
A Full-Fidelity Backup holds the signing key of that authority when the host has a usable authority.
Same-origin protections, request-size limits, deadlines, rate limits, secure cookies, and strict Content Security Policy apply independently of transport choice.

Public Schedule and published Results are unauthenticated.
Crew Only resources return a generic not-found response rather than confirming existence.

### Demo mode

`beamers demo` starts one disposable, representative installation bound to `0.0.0.0:8080` unless `--listen` overrides it.
It enables plaintext browser access with an explicit warning because remote trials are its purpose.
All seeded Accounts use the password `demo`.

The deterministic seed spans two Event days.
It includes Locations, Lanes, Tracks, public Sessions, Favorite Sessions, Entries, Attachments, Displays, roles, capabilities, Audit Entries, and one unused Voting Key.
One Competition accepts submissions.
One is live with presented Entries and an open Voting Window.
One has completed and released Results.
Representative Accounts cover an attendee, a Voting Eligible attendee, a Producer who is also Administrator, and a scoped Operator.

Without `--data-dir`, state uses a fresh temporary directory and is deleted on clean shutdown.
An explicit data directory preserves state and refuses to overwrite an existing installation.

## Resilience and recovery

### Display continuity

Displays retain their last committed frame across server restarts, upgrades, transport interruption, and recoverable rendering failures.
They reconnect with bounded backoff and jitter, verify protocol and markup compatibility, request the current frame, and reload content-addressed assets automatically when required.
Each frame gives the time of its next refresh.
At that time a Display requests a new frame, so a Forecast End, a change of Event day, and the expiry of an Override change the Display with no write.
During a Restore, an upgrade, or a shutdown, the Display routes answer maintenance, and a Display keeps its frame and shows Stale.
Stale stays through failed retries until the server answers with a frame, refuses the Display credential, or names the available versions.
The shutdown drain refuses frame requests, so a Display does not get a frame from a process that is stopping.
Ordinary recovery never requires a manual refresh.

Completed Results Reveals restore directly to final state after reconnect or restart.
A still-running deterministic Reveal may resume from its server-timestamped position or restart its animation, but neither behavior can change released state.

### Storage failure

If SQLite becomes unavailable after startup, ordinary mutations fail closed and Displays retain last committed state.
As one narrow safety exception, a previously authorized Crew Member may issue or clear an explicitly nondurable in-memory Emergency Alert for currently connected Displays.
The control surface labels this degraded path prominently, and the service attempts to persist its evidence if storage recovers.

Unsafe startup storage enters local-only recovery mode.
No Crew, public, Display, or live-control Interface is served.
The `beamers` executable uses host operating-system authority to validate and explicitly install a Restore while preserving suspect state in a non-overwriting quarantine location.
Beamers never silently creates over, replaces, restores, or promotes data.
Healthy administrative maintenance and host recovery are adapters over the same Backup and Restore operations.

### Backup

Versioned conventional archives contain a database snapshot, every referenced immutable Attachment Version, compatibility metadata, and integrity hashes.
The Attachment Store defaults inside the data directory but may use a separately configured local root.
Backups can exclude authentication secrets while retaining Account names, roles, and related structure; this Sanitized Backup is the default.
Beamers does not encrypt backups, so deployments apply external encryption and access control where required.
Full-Fidelity Backup requires recent Administrator re-authentication and explicit acknowledgment of its external protection requirements.
Restore validates integrity and compatibility, stages both database and Attachments, and uses a durable journal to coordinate non-overwriting cross-filesystem cutover.
A Sanitized Restore requires Administrator re-bootstrap and Display re-Enrollment.
The archive format has version 3.
Beamers refuses an archive of each other version with an error that names both versions, when the archive is in the size and entry count limits that apply to each format.
A Full-Fidelity archive holds the certificate and the private key of the local certificate authority as one entry with a SHA-256 check in the manifest, when the host had a usable authority.
A Sanitized archive never holds that entry, and Verify refuses a Sanitized archive that has it or that names it in its manifest.
A Full-Fidelity Backup on a host whose authority files cannot be used succeeds without the entry and reports the reason apart from the manifest.
Restore keeps the authority of the host when the host has one, and installs the authority of the archive only when the host has none.
The Restore preview records which authority the Restore installs, and the apply stops when the authority of the host changed after the preview.
Final Files Export is a separate reproducible public/archive projection and is never authoritative recovery material.

With `--backup-dir`, the server writes a scheduled Backup on an interval while it serves, as ADR 0063 decides.
A run takes its snapshot on a read-only connection of its own and writes the archive outside the gate of the installation.
Each run touches the data directory only in gated sections, and a Restore, an upgrade, or a shutdown revokes the admission of the run before it changes the installation.
The run verifies the archive before it publishes it with a hard link and a directory sync.
Pruning removes only confirmed Backups of the owner of this installation, and never the newest confirmed Backup with the host authority.
A scheduled run does not start while a browser stages a Backup download or a Restore upload, and such a request stops the active run.

A scheduled Backup is not continuous replication, command durability, automatic failover, or a second authority.
Beamers does not replicate the database.

### Health and shutdown

The unauthenticated liveness probe reports only that the process responds and remains healthy during recoverable storage faults.
Readiness requires a usable authoritative database and supported schema.
The absence of an Active Event is an operational state, not a readiness failure.
Detailed storage, backup, telemetry, and stream diagnostics require administrative authentication or local access.

Shutdown uses the hosting platform's declared grace budget.
Readiness becomes false immediately.
An idle service skips traffic drain; otherwise a 30-second profile may continue accepting commands for up to 10 seconds while steering converges, then rejects mutations and drains streams and requests.
The final 10 seconds are reserved for a bounded telemetry flush, the stop of the scheduled Backup, and storage closure.
A scheduled run that is blocked on the Backup directory does not hold the shutdown: storage closes when the budget ends, and the run writes nothing in the data directory after that.
The default 10-second Docker profile begins final shutdown immediately.
The shipped Compose profile sets a 35-second stop grace period and uses the 30-second profile.

## Observability and dependency resilience

One structured `slog.Logger` writes authoritatively to standard error.
When configured, `otelslog` also exports the same records over OTLP so logs correlate with OpenTelemetry traces and metrics.
Telemetry is optional, bounded, and never blocks live control.

An `otelhttp` handler wraps the private listener and the public listener, and instruments every inbound HTTP request on them.
The HTTP server on the host Unix socket has no `otelhttp` handler.
Database instrumentation uses `otelsql` with query text, bind values, DSNs, credentials, and low-value spans disabled.
Telemetry excludes secrets, Attachment contents, and unbounded-cardinality attributes.

The optional development profile uses Grafana's `docker-otel-lgtm` for local inspection.
Restricted `pprof` may be enabled during development or diagnosis; continuous profiling is optional.

Resilience policy belongs at a concrete outbound adapter.
Every outbound operation has a deadline and cancellation.
Retries require classified transient failures, bounded attempts and elapsed time, jittered backoff, and destination-supported idempotency for mutations.
Failsafe-Go may implement these policies when a version-one dependency needs them, but does not wrap arbitrary database transactions or existing telemetry delivery.

## Deployment and upgrades

The supported server target is Linux AMD64.
Beamers ships as a standalone CGo-free binary and an OCI image.
Tested modes are direct execution, a supplied systemd service example, and Docker Compose with explicit persistent storage.

Raspberry Pi devices are Display or operator-console candidates, not authoritative servers.
Local hard-disk ZFS RAID-Z development validates correctness but does not certify the SSD-based latency objective.

Upgrades are manual and offline-capable.
Safe committed migrations run automatically in Maintenance Mode after a verified Backup, against staged state that must pass sanity checks before readiness returns.
Destructive, rollback-incompatible, or unclassified plans require a re-authenticated Administrator preview and approval or a host-authorized fallback.
Declared reader and writer compatibility ranges allow an older binary to retain post-upgrade data where the migration contract permits it.
Rollback otherwise restores the pre-upgrade Backup with the prior binary because version one has no down migrations.

Live operational state normally blocks migration.
An urgent crash, security, or data-visibility fix may use a guarded force-live option requiring exclusive database access, a mandatory reason, a fresh verified Full-Fidelity Backup, prominent confirmation, and an Audit Entry.

## Quality attributes and release gates

### Capacity and latency

The rated version-one envelope is one Active Event with:

- 64 Locations and 64 concurrent Lanes.
- 250 connected Displays.
- 100 active Crew consoles.
- 5,000 combined Sessions and Entries.
- 10,000 downstream public readers using cacheable snapshots and revisioned invalidation.

These are tested targets, not hard configuration limits.
Attachment capacity follows storage and two fixed limits.
One Account can upload 1 GiB to one Event, over all its Attachment Versions, and a Crew upload has no such limit.
Beamers refuses each upload that would leave less than 1 GiB free on the Attachment Store filesystem.
Representative profiles cover typical and large conferences and demoparties.
A diagnostic stress profile retains 25,000 records, 500 Displays, and 200 Crew consoles without promising rated latency.

On a standard GitHub-hosted Linux AMD64 runner with recorded provenance, live commands target durable acknowledgment within 100 milliseconds at p50, 250 milliseconds at p95, and 500 milliseconds at p99.
Connected Displays target committed-Snapshot decoding within 250 milliseconds at p50, 500 milliseconds at p95, one second at p99, and two seconds for every observation.
Online Stage Timer skew targets at most 250 milliseconds.
GitHub-hosted representative and rated capacity runs provide certification evidence; the larger stress profile remains diagnostic.

The reproducible workload and hosted-run procedure are documented in [Capacity verification](capacity.md).

### Accessibility and localization

Public, Display, and Crew surfaces target WCAG 2.2 AA.
Keyboard use, focus, touch targets, screen readers, zoom, contrast, reduced motion, and text over variable media are release concerns rather than optional polish.
Themes must preserve required contrast, using Contrast Scrims where content varies.

The built-in visual direction is neutral and venue-agnostic, because Beamers serves demoparties and conferences equally.
Beamers bundles and self-hosts Chakra Petch for headings and Open Sans for body text.
Version one Themes select only bundled font families.
Bundled Theme Presets carry reviewed value sets: Base, Demoscene, and Conference.
Selecting a Preset populates a Draft Theme Revision and adds no rendering path.

The built-in base Theme feeds an Installation Theme for root, authentication, Public Profiles, and the Backstage shell.
Each Event Theme inherits from it for public pages and Displays and may define controlled signage variants.
Themes configure tokens, branding assets, backgrounds, type choices, transition and effect presets, and motion level.
Arbitrary CSS, HTML, JavaScript, and font upload are prohibited.

Spacing scale, type scale, radii, elevation, and interface density are fixed in the base stylesheet rather than exposed as Theme fields.
They are craft rather than branding, and freezing them keeps the contrast and legibility requirements above enforceable.
Semantic state colors for live, warning, danger, and success are Theme fields, each paired with a fixed ink color and used as a filled surface behind that ink.
Operational state is always carried by text and shape as well as color, and a Session's publication, Audience Visibility, and lifecycle axes are presented separately rather than collapsed into one indicator.

Theme editing creates an immutable Draft Theme Revision.
Preview renders representative pages.
Each Display variant previews through the Display frame renderer, with fixed sample content, no script, and no ambient effect (ADR 0064).
Activation blocks known contrast or legibility failures, but they do not stop the preview.
Rollback activates an earlier revision.
Emergency Alerts always use a certified built-in presentation.

Decorative effects may include built-in starfields and brief non-looping transitions.
A visible pause control stops ambient effects.
Browser reduced-motion and forced-color preferences override the Theme automatically.
Reduced Effects is also available as a persistent anonymous or Account preference and as a Display setting.
Accessibility is inherent to every Theme rather than supplied by an overlay or separate rescue mode.

Version one user-interface copy is English.
Content accepts Unicode and carries Event Locale and optional Content Language metadata.
Public dates use ISO 8601 calendar-date order (`YYYY-MM-DD`) and public times use a 24-hour clock regardless of Event Locale.
Attendee-facing timestamps include the Event time zone where it matters; venue Displays may omit it because their Event zone is implicit.
Numbers and other public metadata follow Event Locale while stored instants remain timezone-safe.

### Release verification

A release requires:

- Deterministic domain tests for timing, daylight-saving changes, ripple, Competitions, Results, and Overrides.
- Real SQLite integration tests for migrations, the Ent authorization tripwire, idempotency, backup, and restore.
- Browser tests from Crew command through durable commit to multiple Displays.
- Fault tests for restart, disconnect, stale clients, storage failure, and forced live upgrade.
- Sustained load and soak testing at the documented capacity envelope.
- A real-hardware Chromium kiosk smoke test.
- Automated and representative manual accessibility review.

A critical version-one path failure blocks release.
An optional integration is a gate only if that integration ships.

## Decision index

### Product, Rundown, and time

- [ADR 0001: Own the live Rundown](adr/0001-own-the-live-rundown.md)
- [ADR 0002: Let crew control Session progression](adr/0002-let-crew-control-session-progression.md)
- [ADR 0003: Separate Timing Policy from boundary rigidity](adr/0003-separate-timing-policy-from-boundaries.md)
- [ADR 0004: Preserve three time layers](adr/0004-preserve-three-time-layers.md)
- [ADR 0005: Isolate Lane timing](adr/0005-isolate-lane-timing.md)
- [ADR 0015: Import into Drafts](adr/0015-import-into-drafts.md)
- [ADR 0016: Use one Event timezone](adr/0016-use-one-event-timezone.md)
- [ADR 0017: Synchronize Displays to server time](adr/0017-synchronize-displays-to-server-time.md)
- [ADR 0022: Separate Session state axes](adr/0022-separate-session-state-axes.md)
- [ADR 0023: Preserve Session Run history](adr/0023-preserve-session-run-history.md)
- [ADR 0024: Activate one Event at a time](adr/0024-activate-one-event-at-a-time.md)

### Displays, public surfaces, and Overrides

- [ADR 0006: Render Views in browsers (amended by ADR 0064)](adr/0006-render-views-in-browsers.md)
- [ADR 0007: Unify temporary content as Overrides](adr/0007-unify-temporary-content-as-overrides.md)
- [ADR 0008: Enroll inputless Displays](adr/0008-enroll-inputless-displays.md)
- [ADR 0018: Compose Views from Regions](adr/0018-compose-views-from-regions.md)
- [ADR 0019: Provide a read-only public Schedule (superseded in part)](adr/0019-provide-a-read-only-public-schedule.md)
- [ADR 0020: Separate public and crew data](adr/0020-separate-public-and-crew-data.md)
- [ADR 0032: Target WCAG 2.2 AA](adr/0032-target-wcag-2-2-aa.md)
- [ADR 0033: Limit version-one localization](adr/0033-limit-version-one-localization.md)
- [ADR 0050: Present public operational time consistently](adr/0050-present-public-operational-time-consistently.md)
- [ADR 0048: Make Displays self-healing across upgrades (amended by ADR 0064)](adr/0048-make-displays-self-healing-across-upgrades.md)
- [ADR 0053: Make the browser Frontend primary](adr/0053-make-the-browser-frontend-primary.md)
- [ADR 0056: Version controlled Themes](adr/0056-version-controlled-themes.md)
- [ADR 0057: Ship a neutral base Theme with bundled Presets](adr/0057-ship-a-neutral-base-theme-with-bundled-presets.md)
- [ADR 0058: Extend the built-in View catalog](adr/0058-extend-the-built-in-view-catalog.md)
- [ADR 0060: Exclude Theme Effects from Display surfaces](adr/0060-exclude-theme-effects-from-display-surfaces.md)
- [ADR 0064: Render Display frames on the server](adr/0064-render-display-frames-on-the-server.md)

### Competitions, Attachments, and Results

- [ADR 0009: Control Competition Slides explicitly](adr/0009-control-competition-slides-explicitly.md)
- [ADR 0021: Own Attachment files](adr/0021-own-attachment-files.md)
- [ADR 0025: Fix Competition Submission Deadlines](adr/0025-fix-competition-submission-deadlines.md)
- [ADR 0026: Stage Results before Prizegiving](adr/0026-stage-results-before-prizegiving.md)
- [ADR 0027: Serialize live control by Program Channel](adr/0027-serialize-live-control-by-program-channel.md)
- [ADR 0055: Tally attendee Votes by Competition](adr/0055-tally-attendee-votes-by-competition.md)

### Authority, identity, and consistency

- [ADR 0010: Run live authority at the venue](adr/0010-run-live-authority-at-the-venue.md)
- [ADR 0011: Store live state in SQLite (amended by ADR 0063 and ADR 0066)](adr/0011-store-live-state-in-sqlite.md)
- [ADR 0012: Use one active service (amended by ADR 0063)](adr/0012-use-one-active-service.md)
- [ADR 0013: Identify Crew Members individually (amended by ADR 0066)](adr/0013-identify-crew-members-individually.md)
- [ADR 0014: Stage structural edits](adr/0014-stage-structural-edits.md)
- [ADR 0028: Reject stale live commands](adr/0028-reject-stale-live-commands.md)
- [ADR 0029: Retain audit history](adr/0029-retain-audit-history.md)
- [ADR 0030: Require secure Crew origins (amended by ADR 0065)](adr/0030-require-secure-crew-origins.md)
- [ADR 0042: Permit a degraded Emergency Alert](adr/0042-permit-a-degraded-emergency-alert.md)
- [ADR 0054: Use Accounts for optional participation (amended by ADR 0066 and ADR 0067)](adr/0054-use-accounts-for-participation.md)
- [ADR 0059: Enforce authorization at the store boundary](adr/0059-enforce-authorization-at-the-store-boundary.md)
- [ADR 0061: Declare authorization in one capability table on the command path](adr/0061-declare-authorization-in-one-capability-table.md)
- [ADR 0065: Warn on plaintext and offer a self-signed mode](adr/0065-warn-on-plaintext-and-offer-a-self-signed-mode.md)
- [ADR 0066: Grant and recover Administrator authority (amended by ADR 0067)](adr/0066-grant-and-recover-administrator-authority.md)
- [ADR 0067: Federate with OpenID Connect providers](adr/0067-federate-with-openid-connect-providers.md)

### Application architecture

- [ADR 0034: Use Ent with pure-Go SQLite](adr/0034-use-ent-with-pure-go-sqlite.md)
- [ADR 0035: Export vendor-neutral telemetry (amended by ADR 0062)](adr/0035-export-vendor-neutral-telemetry.md)
- [ADR 0036: Apply resilience at outbound boundaries](adr/0036-apply-resilience-at-outbound-boundaries.md)
- [ADR 0037: Use Connect for typed Interfaces (superseded by ADR 0062)](adr/0037-use-connect-for-typed-apis.md)
- [ADR 0038: Stream revisioned state with SSE (amended by ADR 0062)](adr/0038-stream-revisioned-state-with-sse.md)
- [ADR 0039: Render server-owned HTML with templ (amended by ADR 0064)](adr/0039-render-server-owned-html-with-templ.md)
- [ADR 0040: Center writes on a command module](adr/0040-center-writes-on-a-command-module.md)
- [ADR 0041: Replicate SQLite optionally with Litestream (superseded by ADR 0063)](adr/0041-replicate-sqlite-optionally-with-litestream.md)
- [ADR 0062: Serve programmatic interfaces as plain JSON](adr/0062-serve-programmatic-interfaces-as-plain-json.md)
- [ADR 0063: Back up on a schedule](adr/0063-back-up-on-a-schedule.md)

### Operations and release

- [ADR 0031: Set the version-one capacity envelope (superseded by ADR 0052)](adr/0031-set-v1-capacity-envelope.md)
- [ADR 0052: Calibrate capacity around Event profiles](adr/0052-calibrate-capacity-around-event-profiles.md)
- [ADR 0043: Fail closed on startup storage errors](adr/0043-fail-closed-on-startup-storage-errors.md)
- [ADR 0044: Separate liveness, readiness, and diagnostics (amended by ADR 0063)](adr/0044-separate-liveness-readiness-and-diagnostics.md)
- [ADR 0045: Adapt shutdown to the platform budget (amended by ADR 0063)](adr/0045-adapt-shutdown-to-the-platform-budget.md)
- [ADR 0046: Support AMD64 native and Compose deployments](adr/0046-support-amd64-native-and-compose-deployments.md)
- [ADR 0047: Keep upgrades explicit and offline-capable (superseded by ADR 0051)](adr/0047-keep-upgrades-explicit-and-offline-capable.md)
- [ADR 0049: Gate releases on system behavior](adr/0049-gate-releases-on-system-behavior.md)
- [ADR 0051: Coordinate maintenance inside Beamers (amended by ADR 0063)](adr/0051-coordinate-maintenance-inside-beamers.md)

## Supporting research

- [Ent feature survey](research/ent-feature-survey.md)
- [Shutdown grace-period research](research/shutdown-grace-periods.md)
