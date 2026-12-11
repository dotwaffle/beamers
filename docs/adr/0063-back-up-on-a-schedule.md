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

With an interval configured, Beamers creates a Backup at each interval without a stop of the service and without a browser session.
A Backup holds the database and the Attachments, in the versioned format that Restore already accepts.
A failed scheduled Backup never blocks live control.
Beamers reports the time and result of the last scheduled Backup in its health information and logs each failure.

## Not promised

A scheduled Backup is not continuous replication.
The recovery point is the configured interval: work after the last Backup is lost if the storage is lost.
Beamers does not copy a Backup to a remote system.
The operator points the directory at storage that survives the loss of the server.

## Limits

Each Backup is a complete copy, so the interval and the retention count set the disk use.
Beamers must refuse to start a Backup when free space is below a safe floor.
A scheduled Backup follows the sanitized-backup policy in ADR 0011 unless the host configuration asks for full fidelity.

## Open points

- The default interval and retention count.
- Whether the host may ask for full-fidelity scheduled Backups.
- The acceptable recovery point for Votes and submissions during an Event.
