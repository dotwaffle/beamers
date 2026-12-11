# Back up on a schedule

Status: draft, not yet implemented.
The owner made the decision.
The guarantee, the limits and the open points await review.
Supersedes ADR-0041.

Beamers removes the embedded Litestream replication adapter.
The server runs the existing Backup on a configured interval while it serves, and writes each Backup to a configured directory.

ADR 0012 promises frequent safe backups, and no scheduler exists.
The command-line Backup needs the service to be stopped, and the online Backup needs a browser session.
The replication adapter accepts only a local file target, copies the database without Attachments, and has no restore command in the Beamers binary.
It links 21 packages, including a metrics client that nothing else uses.

## Guarantee

With a Backup directory configured, Beamers creates a Backup every 15 minutes by default without a stop of the service and without a browser session.
A scheduled Backup is full fidelity: it holds the database with its credentials, and the Attachments, in the versioned format that Restore already accepts.
Beamers keeps the last eight scheduled Backups and one for each of the last seven days by default.
A failed scheduled Backup never blocks live control.
Beamers reports the time and result of the last scheduled Backup in its health information and logs each failure.

## Not promised

A scheduled Backup is not continuous replication.
The recovery point is the interval, 15 minutes by default: work after the last Backup is lost if the storage is lost.
Beamers does not copy a Backup to a remote system.
The operator points the directory at storage that survives the loss of the server.

## Limits

Each Backup is a complete copy, so the interval and the retention count set the disk use.
Beamers must refuse to start a Backup when free space is below a safe floor.
A scheduled Backup is as sensitive as the database, so the directory needs the same access control.
This is an exception to the sanitized default of ADR 0011, which still governs a Backup that a person downloads.

## Open points

- Whether the host may ask for sanitized scheduled Backups.
- Whether a shorter interval applies while a Voting Window is open.
