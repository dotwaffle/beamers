# Back up on a schedule

Status: accepted, not yet implemented.
Supersedes ADR-0041.
Amends ADR-0011, ADR-0012, ADR-0044, ADR-0045 and ADR-0051.

Beamers removes the embedded Litestream replication adapter.
The server runs a Backup on a configured interval while it serves, and writes each Backup to a configured directory.

ADR 0012 promises frequent safe backups, and no scheduler exists.
The command-line Backup needs the service to be stopped, and the online Backup needs a browser session.
The replication adapter accepts only a local file target, copies the database without Attachments, and has no restore command in the Beamers binary.
It links 21 packages, including a metrics client that nothing else uses.

## Guarantee

With a Backup directory configured, Beamers attempts a Backup every 15 minutes by default, without a stop of the service and without a browser session.
One scheduled Backup runs at a time, and a run that is still active when the next is due causes that next run to be skipped and reported.
A scheduled Backup is full fidelity: it holds the database with its credentials, and the Attachments, in the versioned format that Restore accepts.

A scheduled Backup takes its database snapshot on a connection of its own, never on the writer connection, and within a time limit.
It releases the snapshot before it copies Attachments and writes the archive.
The Attachment inventory comes from the snapshot, and Beamers verifies each referenced hash.
The time that a live command waits must stay inside the capacity targets of ADR 0052 while a Backup writes to a slow or failing destination, and a test must show it.

Before a run, Beamers checks free space for the live database and its write-ahead log, for the staging area, and for the destination, and it accounts for a filesystem that they share.
Beamers stops a Backup before the Backup can exhaust the space that the live database needs.

Beamers publishes an archive only after it verifies the archive and syncs it to storage.
It keeps the last eight scheduled Backups and the newest successful one for each of the last seven UTC days, by default.
It prunes only after a verified publication, only archives that the scheduler of this installation wrote, and never the last verified archive.
On start, it removes staging files that an interrupted run left.

Beamers reports, in authenticated or local diagnostics as ADR 0044 requires: the time and result of the last attempt, the snapshot time and age of the last durable Backup, and the count of skipped runs.
It logs each failure and reports a Backup that is overdue.
Shutdown cancels a running Backup and waits for it inside the platform budget of ADR 0045, in place of the final replication synchronization.
A scheduled Backup does not run during Restore, upgrade, or Maintenance Mode.

## Not promised

A scheduled Backup is not continuous replication.
The interval is the time between attempts, not a recovery point.
A Backup takes time and can fail, so the work that a storage loss destroys can exceed 15 minutes, and the diagnostics state the real age.
Beamers does not copy a Backup to a remote system.
The operator points the directory at storage that survives the loss of the server.

## Limits

Each Backup is a complete copy, so the interval and the retention count set the disk use.
A scheduled Backup is as sensitive as the database.
The explicit host configuration of the directory is the authorization for an unattended full-fidelity Backup.
This is an exception to the sanitized default of ADR 0011 and to the fresh authentication that ADR 0051 requires, and both still govern a Backup that a person requests.
Beamers validates the owner and the permissions of the directory, and the directory must be outside the data directory and the Attachment Store.
The host may ask for sanitized scheduled Backups.
The interval is configurable, and it does not change by itself while a Voting Window is open.
