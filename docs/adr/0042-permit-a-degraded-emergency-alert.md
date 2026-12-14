# Permit a degraded Emergency Alert

If the authoritative SQLite database becomes unavailable or unwritable after startup, Beamers rejects every ordinary state-changing command, including Urgent Notice and Technical Difficulties commands.
Displays continue their last committed state.
As a narrow safety exception, an already-authenticated Crew Member whose applicable Emergency Alert capability was validated before the failure may explicitly activate or clear an in-memory Emergency Alert.

The control surface labels this path as severely degraded and nondurable before confirmation.
The alert reaches currently connected Displays and is included in Display snapshots while the process remains alive, but it may disappear on restart.
No new login, permission grant, target expansion, or other authority change is accepted while authorization cannot be revalidated.

Beamers emits the failure and degraded commands immediately to standard error and configured OpenTelemetry sinks.
It retains their command identities and audit details in memory and attempts to persist the resulting active state, Command Receipts, and Audit Entries when storage recovers.
If the process exits first, that evidence and any active degraded alert are lost.

A degraded outcome is provisional, and a durable Command Receipt wins over it.
Recovery persists each queued command in order, with one exception.
When memory holds the clear of an alert, recovery records the clear in the transaction of the alert, before the commands between the two, as ADR 0026 states.
When the command ID of a queued command already has a durable Command Receipt, recovery replays that receipt.
A replayed activation can name an Override ID other than the ID that memory gave.
Recovery does not change the ID from memory to the durable ID, so the ID from memory names no alert after recovery.
When the payload differs, recovery records the conflict.
Storage can refuse a queued command, for example the clear of an alert that did not persist.
Recovery then records the refusal with its Command Receipt and Audit Entry, as the durable path does.
In each of these cases, the command leaves the queue, and the later commands persist.
An error that is not a refusal, such as an I/O failure, stops recovery, and recovery retries the command.
When the durable outcome of a command differs from its outcome in memory, Beamers logs one warning.
The warning gives the command ID, the action, and the two outcomes.
The control page shows notices that come from the recorded outcome of each command only.
Recovery does not read the state of an alert to decide a notice, and a notice does not state the current state of an alert.
The rules are these:

- An activation that recovery records as a replayed success with another Override ID gets a notice that names the ID from memory and the durable ID.
  It tells the operator to use the durable ID to clear the alert if that alert is still active.
  This notice shows also when memory cleared the alert, because that clear named the ID from memory.
- Another activation that recovery records as a refusal or a command ID conflict gets a notice that storage did not record the alert, unless memory also cleared it.
- A clear that recovery records as `command_id_conflict`, `override_revision_conflict`, `override_scope_denied`, `override_invalid_input`, `producer_required`, `event_not_active`, or `stage_message_configuration_revision_conflict` gets a notice that the clear was not recorded.
  It tells the operator to check whether the alert is still active.
- A clear that recovery records as `override_not_found` gets the same notice when the same recovery recorded the activation of its alert as accepted with that ID.
  This happens when a durable clear of a future ID recorded the refusal before a degraded activation got that ID.
- Every other clear that recovery records as `override_not_found` gets no notice, only the warning.

The notices stay until the next recovery that drains a queue, and a restart removes them.
A notice shows only to an actor who holds the Emergency Alert capability and the scope that the target of the alert resolves to in durable storage at the time of the request.
Storage resolves that scope in one read transaction.
When that scope does not resolve, the notice does not show.

Each process reserves a block of 10,000 Override IDs at startup, and its degraded alerts use IDs from that block only.
A later process, and each durable Override, gets an ID above that block, so an Override ID names at most one alert.
Startup thus needs a write to the database.
A Restore of an older Backup sets the reservation back to the state in that Backup.
A client from before the Restore can then name an ID that a later alert uses.
This is an accepted limit.

This is an explicit exception to the transactional durability rules in ADRs 0028 and 0040.
It exists only so a storage failure cannot prevent urgent safety communication; the Venue's emergency systems remain authoritative.
