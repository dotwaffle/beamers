# Back up on a schedule

Status: accepted, implemented.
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

## Implementation status

The scheduled Backup is implemented in `internal/scheduledbackup` and runs in the server.
The replication adapter is removed: the `internal/replication` package, the Litestream module and the modules that only it needed, the `--replica-url` flag, the replication step of the shutdown sequence, and the `replication` object of the diagnostics.
The server refuses `--replica-url` as an unknown flag.
The `System Actor` class for replication is removed with it.

- The `serve` flags are `--backup-dir`, `--backup-interval` (default `15m`, minimum `1m`), `--backup-sanitized`, `--backup-keep-last` (default 8, minimum 1), and `--backup-keep-days` (default 7).
  A Backup flag without `--backup-dir` stops the start.
- The server refuses a Backup directory that does not exist, that another user owns, that the group or other users can access, or that overlaps the data directory or the Attachment Store.
  It also compares the device and the inode of the Backup directory with the data directory, the Attachment Store, `tls`, and `.beamers-backup-staging`.
- The owner of an installation is `.beamers-backup-owner` in the data directory.
  The state record is `.beamers-scheduled-backup.json`, and the staging directory is `.beamers-backup-staging`.
- Each run opens the Backup directory once as an `os.Root` handle, through the configured path, and does each operation on the Backup directory through it.
  The run checks the identity of the configured path again before it reports success and before it prunes.
- The snapshot uses a read-only SQLite connection with `VACUUM INTO` and a limit of 2 minutes.
- The run verifies the archive and compares its database hash with the checked snapshot before it publishes the archive.
  After the link, the run requires the published name to be the file that it verified, by device, inode, and size.
  The descriptor that the run verified stays open until this comparison, so its inode cannot be reused.
- The state record has version 2 and holds the size and the modification time of each confirmed archive.
  Reconcile and pruning compare them with the file under the name.
  A changed file is not deleted in that run, is reported in `changed`, and becomes an unconfirmed name that a later run checks again.
  Before it prunes, the run checks the archive that it published again, and on a difference it fails and prunes nothing.
  The names of a record of version 1 are verified again before they can be pruned.
  A replacement between the last check and the delete is not detected.
- The Backup directory must be private to the service user.
  Beamers detects a Backup directory or an archive that changed between runs.
  It does not defend against a program with the rights of the service user or of root that changes files in the Backup directory at a chosen moment during a run.
  Three cases are known.
  An archive replaced by another valid archive under a confirmed name is treated as unknown on a later run, and can then be confirmed and pruned.
  A file swapped for a named pipe between the check and the open can block the run.
  The run removes its own temporary file after a revocation.
- A Restore, an upgrade, and a shutdown revoke the admission of the active run.
  A revoked run starts no further change of the data directory, also after the installation opens again.
  A change that it started before the revocation can complete.
- A browser Backup download, a Restore preview of the API, and a Restore upload of the Backstage page stop the active run and block a new run until they end.
- The shutdown stops the scheduler inside its budget and closes storage when the budget ends, also when a run is still blocked.
  A blocked run can stay until the process exits.
- An I/O error while the owner file is read fails one run.
  Only an owner file that is not a regular file, or that holds other content, stops the scheduler.
- Diagnostics report the scheduled Backup in the `backup.scheduled` object.
- The capacity soak takes `BEAMERS_CAPACITY_BACKUP=slow` or `failing` to run Sanitized scheduled Backups every 5 seconds on the device of the data directory during the measured window.
