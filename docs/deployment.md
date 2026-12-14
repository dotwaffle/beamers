# Deploy Beamers at a venue

Beamers supports Linux AMD64 as a direct CGo-free binary, a systemd service, and Docker Compose.
All three profiles use:

- database state under `/var/lib/beamers/data`;
- the Attachment Store under `/var/lib/beamers/attachments`;
- direct TLS on port 8443; and
- a 30-second graceful-stop budget with 35 seconds of platform kill grace.

The binary embeds its web assets and IANA timezone database.
Serving and upgrading require no CDN, Node runtime, update service, or internet connection.

## Certify a release commit

Before tagging, wait for the commit's `Browsers` workflow and run the complete Capacity certification against that same commit:

```sh
gh workflow run Capacity --ref main -f profile=all
```

Attach the completed manual browser, kiosk, and accessibility evidence to issue \#51 and close it only when every check passes.
A repository owner, member, or collaborator must include a separate line in the evidence comment with the exact release candidate commit:

```text
Certified commit: FULL_40_CHARACTER_COMMIT_SHA
```

The release commit is the commit that you tag.
The tag workflow accepts a certified commit that is the release commit.
It also accepts a certified commit that is an ancestor of the release commit, if the change between them touches only documentation.
A change touches only documentation when every changed path is under `docs/` or ends in `.md`.
The workflow checks both the old path and the new path of a renamed file.
It reads the raw path, so unusual file names do not change the result.

The `cmd/releasegate` program makes these checks.
The tag workflow runs it before the release job.
It is not part of the release binary.
The workflow finds certified commits in the comments of issue \#51.
A certification is a line of the form `Certified commit: SHA` anywhere in a comment.
The comment author must be an owner, member, or collaborator.
SHA is 40 hexadecimal digits.
The workflow ignores trailing white space and a carriage return at the end of the line.
It reads upper-case hexadecimal digits as lower case.
A comment can hold more than one certification line.
The workflow reads the current text of each comment.

If the issue names more than one qualifying commit, the workflow uses the nearest one.
The nearest certified commit is the one with the fewest commits that the release commit has and the certified commit does not.
This is the count that `git rev-list --count CERTIFIED..RELEASE` prints.
It counts commits, not parent links, so a merge can make a commit with a longer path the nearer one.
The workflow does not use another certified commit if the nearest one has no evidence.
It stops when a Git command or a GitHub API call fails.

The Browser and Capacity evidence must belong to the certified commit that the workflow uses.
The workflow prints that commit and the changed documentation paths in the release log.
The release job sets `SOURCE_DATE_EPOCH` to the commit time of the certified commit.
A documentation-only release then builds the same artifacts as the certified commit.

The program needs a full, unmodified checkout.
It refuses a shallow repository.
It also refuses a repository with a non-empty `info/grafts` file.
The tag workflow checks out the full history.

Documentation files are not embedded in the binary.
`mise run check` runs a Go test that fails if a `go:embed` pattern matches a file under `docs/` or a `.md` file.
It checks the host build and the release build of `cmd/beamers`.

The tag workflow rejects missing, failed, partial, expired, or wrong-commit Browser and Capacity evidence before building release artifacts.
It also rejects a release commit that has no certified commit as described above.

## Verify release files

Obtain release files and their checksum files outside the venue network.
Verify them before copying them into place:

```sh
sha256sum --check beamers-linux-amd64.sha256
sha256sum --check beamers-image-linux-amd64.tar.sha256
sha256sum --check beamers-oci-linux-amd64.tar.sha256
```

`beamers-image-linux-amd64.tar` is the loadable Docker archive.
`beamers-oci-linux-amd64.tar` is the equivalent OCI-layout archive for OCI-native tooling.

## Install the binary

Direct and systemd deployments keep versioned binaries so rollback never depends on another download:

```sh
install -d -o root -g root -m 0755 /usr/local/lib/beamers
install -o root -g root -m 0755 beamers-linux-amd64 \
  /usr/local/lib/beamers/beamers-VERSION
ln -sfn /usr/local/lib/beamers/beamers-VERSION /usr/local/bin/beamers
```

## Prepare persistent state

Create one unprivileged service identity and persistent parent directory:

```sh
useradd --system --home-dir /var/lib/beamers --shell /usr/sbin/nologin beamers
install -d -o beamers -g beamers -m 0700 /var/lib/beamers
install -d -o root -g beamers -m 0750 /etc/beamers
install -o root -g beamers -m 0644 venue.crt /etc/beamers/tls.crt
install -o root -g beamers -m 0640 venue.key /etc/beamers/tls.key
```

The certificate must cover the host name used by Crew Members and Displays.
A venue without a certificate can skip the two certificate lines and use the self-signed mode.
See "Serve HTTPS without a certificate from the operator".
Keep the database, Attachment Store, and their adjacent Beamers access locks inside the persistent `/var/lib/beamers` parent.

Initialize once before starting any service:

```sh
sudo -u beamers /usr/local/bin/beamers init \
  --data-dir=/var/lib/beamers/data \
  --attachments-dir=/var/lib/beamers/attachments
```

Then issue the one-time Administrator bootstrap credential while the server is stopped:

```sh
sudo -u beamers /usr/local/bin/beamers bootstrap \
  --data-dir=/var/lib/beamers/data
```

## Run the binary directly

```sh
sudo -u beamers /usr/local/bin/beamers serve \
  --data-dir=/var/lib/beamers/data \
  --attachments-dir=/var/lib/beamers/attachments \
  --listen=0.0.0.0:8443 \
  --tls-cert=/etc/beamers/tls.crt \
  --tls-key=/etc/beamers/tls.key \
  --shutdown-timeout=30s
```

Send `SIGINT` or `SIGTERM` directly to this process.
Do not place it behind a shell wrapper that remains PID 1.
A direct invocation has no platform kill deadline of its own; give the process at least 35 seconds before forcing termination, matching the margin the shipped systemd and Compose profiles give it.

## Serve HTTPS without a certificate from the operator

The self-signed mode needs no certificate files.
Beamers creates a local certificate authority in the `tls` directory of the data directory and serves HTTPS with a certificate from it.
Only the authority is on disk, as `authority.pem` and `authority-key.pem`.
The server certificate and its key exist only in memory, and each start issues a new one.

```sh
sudo -u beamers /usr/local/bin/beamers serve \
  --data-dir=/var/lib/beamers/data \
  --attachments-dir=/var/lib/beamers/attachments \
  --listen=0.0.0.0:8443 \
  --tls=self-signed \
  --tls-name=beamers.venue.example \
  --tls-name=192.0.2.10 \
  --shutdown-timeout=30s
```

Give one `--tls-name` for each DNS name and IP address that a device uses to reach the server.
With no `--tls-name`, the certificate covers the hostname of the machine, `localhost`, and the non-loopback addresses that the host has when the service starts.
A name is a DNS hostname or a plain IP address.
Write an IP address without brackets, without a port, and without an IPv6 zone such as `%eth0`.
Do not combine `--tls=self-signed` with `--tls-cert` and `--tls-key`.

The authority is valid for ten years and the server certificate for 90 days.
A server certificate never lasts longer than the authority.
Give at most 100 names.
The Attachment Store cannot be inside the `tls` directory.
Beamers replaces the server certificate itself when 30 days remain, without a restart.
The Administrator diagnostics show both expiry dates and the last renewal failure in the `tls` block.
The `status` there is `ready` only while a device that trusts the authority accepts both certificates.

A browser trusts the server only after the device trusts the authority.
An attendee phone does not, so it shows a browser warning.
Use a public certificate when attendees must reach the server over HTTPS.

### Install the authority on a Crew device or a Display

1. Read the `authority` path and the `authority_sha256` value from the startup log line of the `tls` component.
2. Copy `tls/authority.pem` from the data directory to the device.
   This file is public.
   Never copy `authority-key.pem`.
3. Compare the SHA-256 fingerprint that the device shows for the certificate with the `authority_sha256` value.
4. Add the certificate to the trusted certificate authorities of the device:
   - Debian or Ubuntu: copy it to `/usr/local/share/ca-certificates/beamers.crt`, then run `update-ca-certificates`.
     Firefox and Chromium on Linux can keep their own lists, so also import the file in the certificate settings of the browser.
   - macOS: open the file in Keychain Access, add it to the System keychain, and set its trust to "Always Trust".
   - Windows: open the file, select "Install Certificate", and put it in "Trusted Root Certification Authorities".
   - Android and iOS: install the file as a CA certificate in the security settings, then turn on full trust for it where the system asks.
5. Open the server address on the device and make sure that the browser shows no certificate warning.

The authority can sign a certificate for any name, and each device that trusts it accepts that certificate.
Keep the data directory readable only by the service user.

### Replace the authority

Replace the authority when its key is exposed, when the `tls` directory is lost, or before the authority expires.

1. Stop the service.
2. Delete the `tls` directory of the data directory.
3. Delete each copy of the old `authority-key.pem`, also the copy in a data directory that a Restore set aside.
   A Full-Fidelity Backup of format 3 from before this step can hold the old key.
   Delete each such Backup, or keep it where no other person can read it.
4. Start the service with `--tls=self-signed`.
   Beamers creates a new authority and a new server certificate.
5. Remove the old authority from each Crew device and Display, and install the new one.

Beamers does not start in the self-signed mode when the `tls` directory holds only one of `authority.pem` and `authority-key.pem`.
Put the missing file back, or replace the authority.
A `tls` directory with neither file gets a new authority, as a missing directory does.
Beamers also does not start when the authority has expired, or when the clock of the host is before the start date of the authority.
In local recovery mode, the self-signed mode is off and the loopback listener uses plain HTTP.

### Back up and restore the authority

A Full-Fidelity Backup of format 3 holds the signing key of the local certificate authority when the host has a usable authority.
A Backup of format 2 never holds it.
A person with a copy of a Backup that holds the key can make a certificate that each device that trusts the authority accepts.
Protect each Full-Fidelity Backup as you protect `authority-key.pem`.
A Sanitized Backup never holds the authority.

The Backup keeps the certificate and the key as one entry, `authority/bundle.pem`.
The manifest records the SHA-256 and the size of that entry.
A Full-Fidelity Backup leaves the authority out when the `tls` directory of the host cannot be used, for example when it holds only one of the two files.
The Backup then succeeds and reports the reason.
The browser download writes a log line.
An upgrade writes a log line, puts the reason in its report as `authority_omitted`, and `upgrade apply` prints a warning.
The `backup` command makes only Sanitized Backups, so it never omits the authority.

A Restore keeps the authority of the host when the host has one, so each device keeps its trust.
When the host has no authority, a Restore installs the authority of the Backup, if the Backup holds one.
A Restore onto a new host keeps the trust of each device only when the Backup holds the authority that the devices trust.
The `authority_source` of the preview is then `archive`.
When neither has an authority, self-signed mode makes a new authority at the next start.
Install that authority on each device.

The Restore preview shows which authority the Restore installs, as `authority_source` with the value `host`, `archive`, or `none`.
The Backstage installation page shows the same.
The preview stops when the `tls` directory of the host cannot be used.
Repair the directory or delete it, then prepare the Restore again.
The apply stops before it moves a file when the authority of the host changed after the preview.
Prepare the Restore again.

An authority that has expired or is not yet valid does not stop a Restore.
The preview and the apply show a warning, because self-signed mode does not start with such an authority.
Correct the clock of the host, or replace the authority as "Replace the authority" shows.

When the old data directory had an authority, the copy that a Restore sets aside keeps the authority key until the operator deletes it.

### Get a public certificate with a DNS-01 challenge

A public certificate works on each device with no installation.
The DNS-01 challenge proves control of a public domain name with a DNS record, so the server needs no inbound connection from the internet.
It needs a public domain name, and internet access when the certificate is issued and renewed, but none during the Event.

1. Choose a name in a public domain that you control, for example `beamers.example.org`.
2. Request a certificate for that name from a certificate authority that supports ACME, with the DNS-01 challenge.
   With Certbot and manual DNS records, the command is `certbot certonly --manual --preferred-challenges dns -d beamers.example.org`.
   An ACME client with a plugin for your DNS provider can renew without manual steps.
3. Add the TXT record that the client names, and wait until the client completes the challenge.
4. Install the certificate chain and the private key as `/etc/beamers/tls.crt` and `/etc/beamers/tls.key`, as "Prepare persistent state" shows.
5. Make the name resolve to the venue address of the server on the venue network, with the venue DNS server or a public record that holds the private address.
6. Renew the certificate before the Event when it expires in less than the length of the Event plus one week, then restart the service.

## Configure SceneID

Create a SceneID OAuth client with this callback URL:

```text
https://BEAMERS-HOST/auth/federation/sceneid/callback
```

Store its secret in a host-readable file, then add:

```sh
--sceneid-client-id=CLIENT-ID \
--sceneid-client-secret-file=/etc/beamers/sceneid-secret \
--sceneid-callback-url=https://BEAMERS-HOST/auth/federation/sceneid/callback
```

Add `--sceneid-allow-account-creation` to let new SceneID identities create Accounts while the installation Registration Policy is open.
Without it, previously linked identities may sign in and authenticated Accounts may link SceneID.
SceneID requires HTTPS except on a loopback listener.
The client secret is not stored in browser configuration or Backups.

## Configure PeeringDB

Create a confidential PeeringDB OAuth application with this redirect URI:

```text
https://BEAMERS-HOST/auth/federation/peeringdb/callback
```

Store its secret in a host-readable file, then add:

```sh
--peeringdb-client-id=CLIENT-ID \
--peeringdb-client-secret-file=/etc/beamers/peeringdb-secret \
--peeringdb-callback-url=https://BEAMERS-HOST/auth/federation/peeringdb/callback
```

Add `--peeringdb-allow-account-creation` to let new PeeringDB identities create Accounts while the installation Registration Policy is open.
Beamers uses the issuer `https://auth.peeringdb.com/oauth2` and asks for the scopes `openid` and `profile`.

## Configure an OpenID Connect provider

Beamers can use other OpenID Connect providers.
A provider must publish a discovery document, support the authorization code flow with PKCE (S256), and sign ID Tokens with RS256, ES256 or EdDSA.

1. Choose a provider ID of lowercase letters, digits and hyphens, for example `conference`.
   Do not use `sceneid` or `peeringdb`.

2. Register a confidential client at the provider with this redirect URI:

   ```text
   https://BEAMERS-HOST/auth/federation/conference/callback
   ```

3. Store the client secret in a host-readable file, for example `/etc/beamers/conference-secret`.

4. Write a provider file, for example `/etc/beamers/conference.json`:

   ```json
   {
     "id": "conference",
     "label": "Conference Login",
     "issuer": "https://login.conference.example",
     "client_id": "CLIENT-ID",
     "client_secret_file": "/etc/beamers/conference-secret",
     "callback_url": "https://BEAMERS-HOST/auth/federation/conference/callback",
     "allow_account_creation": false
   }
   ```

5. Add `--oidc-provider=/etc/beamers/conference.json` to the service command.
   Give the flag one time for each provider.

The `issuer` value must be the issuer of the discovery document, character for character.
The path of `client_secret_file` must be absolute.
The server does not start when a file has an unknown member, or when two providers have the same ID or the same issuer.
The label shows on the sign-in page, for example "Sign in with Conference Login".

Beamers keys each Federated Identity by the issuer and the subject.
A change of the provider ID keeps the linked identities.
A change of the issuer makes a new set of identities, and the old links no longer sign in.

An Administrator can use a provider for the fresh proof before a change of Administrator authority.
The provider must send the `auth_time` claim, and Beamers asks the person to sign in again with `prompt=login`.
A proof is valid for five minutes after the time of authentication.

Beamers contacts a provider when a person first uses it, and not at startup.
When the provider is unavailable, its sign-in gives an error, and Beamers tries again after a delay of 5 seconds to 5 minutes.
The other providers continue to work.

## Remove the replication flag

Beamers no longer replicates the database with Litestream, and the server refuses `--replica-url` as an unknown flag.
A host that passed `--replica-url` must remove the flag, or the server does not start.
The server starts without `--backup-dir`, but then it writes no scheduled Backup.
Set `--backup-dir` when you remove `--replica-url`, as "Back up on a schedule" describes.

A scheduled Backup holds the database and the Attachments.
`beamers backup` archives them together too, but it needs the exclusive installation lock that `serve` holds, so stop the service before you run it.
A Backup while the service runs needs an Administrator session in Backstage, or the scheduled Backup.
Protect Attachments that are older than your first scheduled Backup with a Backup of the whole installation.

## Back up on a schedule

Add `--backup-dir` to make the server write a Backup on an interval while it serves:

```sh
--backup-dir=/mnt/offsite/beamers-backups
```

Each scheduled Backup holds the database and the Attachments in archive format 3.
A scheduled Backup is Full-Fidelity by default, so it holds the credentials and the key of the local certificate authority.
Protect the Backup directory like the data directory.
The configuration of `--backup-dir` by the host is the authorization for an unattended Full-Fidelity Backup.

These flags apply:

| Flag | Default | Effect |
| --- | --- | --- |
| `--backup-dir` | none | Turns the scheduled Backup on and names its directory. |
| `--backup-interval` | `15m` | Sets the time between two attempts. The minimum is `1m`. |
| `--backup-sanitized` | off | Writes Sanitized Backups. |
| `--backup-keep-last` | `8` | Keeps this number of the newest scheduled Backups. The minimum is 1. |
| `--backup-keep-days` | `7` | Also keeps the newest scheduled Backup of each of this number of UTC days. |

The server refuses to start when you set one of the other flags without `--backup-dir`.

### Prepare the Backup directory

Make the directory before the service starts:

```sh
sudo install -d -o beamers -g beamers -m 0700 /mnt/offsite/beamers-backups
```

The server refuses to start in each of these cases:

- The directory does not exist, or it is not a directory.
- The service user does not own the directory.
- The group or other users have access to the directory.
- The directory is inside, equal to, or a parent of the data directory or the Attachment Store.
- The directory is the same directory as the data directory, the Attachment Store, `<data-dir>/tls`, or `<data-dir>/.beamers-backup-staging`, through a different path.
- The Attachment Store is inside, equal to, or a parent of `<data-dir>/tls` or `<data-dir>/.beamers-backup-staging`.

The server compares paths after it resolves the links.
It also compares the device and the inode of each directory.
Keep the data directory, the Attachment Store, and the Backup directory as three different directories.
Do not make one of them visible through another with a bind mount or another alias.
Beamers cannot see each alias, and a layout with an alias is not supported.

### Files of the scheduled Backup

The server writes these files in the data directory:

- `.beamers-backup-owner` holds the owner of this installation: 32 lowercase hexadecimal characters and a newline.
- `.beamers-scheduled-backup.json` records the confirmed Backups, the protected Backup, and the unconfirmed names.
- `.beamers-backup-staging/` holds the database snapshot of a run until the run ends.

The server writes these files in the Backup directory:

- `beamers-<owner>-<YYYYMMDDTHHMMSSZ>.beamers-backup` is a published Backup.
  The stamp is the UTC creation time in the manifest, in whole seconds.
- `.beamers-<owner>-<stamp>.partial` is a Backup that a run writes.
  A failed run removes it, and the next run removes a partial file that a stopped process left.

The server never changes a file in the Backup directory with another name or another owner.
Give each installation a Backup directory of its own.
Two installations that share one Backup directory are not supported.
A Backup does not hold the owner file, and a Restore replaces the data directory with the owner file in it.
So after a Restore, the installation makes a new owner, and it does not prune the Backups of the earlier owner.
Delete those by hand when you do not need them.

If you clone a data directory with a filesystem copy, delete `.beamers-backup-owner` in the clone before the clone starts.
If the owner file is not a regular file, or holds other content, the scheduled Backup stops and diagnostics show the error.
Check the file first.
When you delete it, the installation makes a new owner, and it never prunes the Backups of the old owner.
An error while the server reads the file, such as an I/O error, fails only that run, and the next run tries again.

### What a run does

A run takes a snapshot of the database on a read-only connection of its own, with a time limit of 2 minutes.
For a Sanitized Backup, the run removes the credentials from the snapshot.
The run writes the partial file and verifies it through the open file.
It then links the partial file to the final name, and checks that the final name is the file that it verified.
If another file took the place of the partial file, the run fails with the reason class `archive_changed`, and the final name stays as an unconfirmed name.
The run then syncs the directory, removes the partial name, records the new Backup with its size and modification time, and prunes.

Pruning keeps the newest `--backup-keep-last` Backups, and the newest Backup of each of the last `--backup-keep-days` UTC days.
Pruning never removes the Backup that the run published.
It never removes the protected Backup: the newest confirmed Backup that holds the authority of the host.
So a Sanitized run, or a run on a host with no usable authority, keeps one Backup with the authority.
A run that cannot delete a Backup reports it in diagnostics, and the run does not fail.

Before the run deletes a Backup, it checks the file under the name through the directory handle.
The file must be a regular file, not a link, with the size and the modification time that the record holds.
A file that changed is not deleted in that run.
Diagnostics show its name in `changed`, and the name becomes an unconfirmed name.
The next run checks the name again: if it holds a valid archive with the right stamp, the run confirms it, and pruning can delete it later.
Before it prunes, the run also checks the Backup that it published.
If that Backup changed, the run fails with the reason class `archive_changed`, the Backup becomes an unconfirmed name, and the run prunes nothing.
A file that another program replaces after this check and before the delete is not detected.
A replacement with the same size and the same modification time is not detected either.

Only one run is active at a time.
When the next run is due and a run is still active, the server counts a skipped run and logs it.
The next run starts at the first time that is due after the active run ends.
The server does not run a missed Backup later.

A scheduled run does not start during a Restore, an upgrade, Maintenance Mode, or a shutdown.
It does not start while a browser downloads a Backup or uploads a Restore.
When such a browser request starts, it stops the active run.
If the clock moved back and the new stamp is not later than the newest Backup, the run fails with "clock is behind the last Backup".

### Unconfirmed names

At the start of each run, the server checks each published name of this owner that the record does not confirm.
It verifies the archive, compares the manifest time with the stamp in the name, and syncs the file and the directory.
The server also checks each confirmed name against the size and the modification time in the record.
A confirmed name whose file changed leaves the confirmed set and becomes an unconfirmed name.
A name that fails a check stays as an unconfirmed name.
The server reports it in diagnostics and checks it again in the next run.
The server does not delete a name while it is unconfirmed, and pruning does not count it.
A name that passes a later check becomes confirmed, and pruning can then delete it.
A record that an earlier version wrote has no size and no modification time.
The first run of this version verifies each of its names again before the name can be pruned.
Look at each unconfirmed name.
Delete it by hand when it is damaged.

### Disk space

Space is a bounded best effort, not a hard bound.
Before a run, the server requires this free space:

- The data filesystem: the reserve of 1 GiB, plus 4 times the size of the database and its write-ahead log.
- The Backup filesystem: the size of the database, plus the size of the Attachments, plus 64 MiB.
- When the two are one filesystem: the sum, with the reserve one time.

Before each step and each 64 MiB of writes, the run requires the reserve plus 64 MiB on the data filesystem, and the bytes still to write on the Backup filesystem.
A run that stops removes its partial file and its staging.
The temporary and write-ahead-log use of SQLite during the snapshot is an estimate, so the run can use some of the reserve for a short time.
The server does not count space that other programs use.

### Limits

A call to the Backup directory that the kernel does not return from cannot be stopped, for example on a network mount that went away.
A shutdown, a Restore, and an upgrade wait for such a run only inside their time budget, and then continue.
A shutdown does not wait past its budget, and a blocked run can stay until the process exits.
A run whose admission the server revoked starts no further change of the data directory.
A change that the run started before, such as a snapshot or a sync, can still complete.
Diagnostics show `earlier_run_blocked` as true until the run returns, and no other run starts before then.

The server checks the configured path of the Backup directory at the start of a run, before it reports success, and before it prunes.
If the path is a link that points to another directory now, the run fails with the reason class `directory_changed`.
Restart the service after you change the Backup directory.

The Backup directory must be private to the service user.
Beamers detects a Backup directory or an archive that changed between runs.
It does not defend against a program with the rights of the service user or of root that changes files in the Backup directory at a chosen moment during a run.
These cases are known:

- Another program replaces an archive under a confirmed name with another valid archive that has the same stamp.
  A later run treats the name as unknown, verifies it, and can then confirm it and prune it.
- Another program replaces a file with a named pipe after the run checked the name and before the run opened it.
  The open can block the run.
- After a revocation, the run still removes its own temporary file of the state record or the owner file.

A scheduled Backup is not continuous replication.
The interval is the time between attempts, not a recovery point.
Beamers does not copy a Backup to a remote system.
Put the Backup directory on storage that survives the loss of the server.

### Read the diagnostics

The `backup.scheduled` object of `/diagnostics` shows the scheduled Backup:

| Field | Meaning |
| --- | --- |
| `enabled`, `interval_seconds`, `mode`, `keep_last`, `keep_days` | The settings. |
| `stopped` | The error that stopped the scheduled Backup, for example a damaged owner file. |
| `running_since` | The start time of the active run. |
| `earlier_run_blocked` | A canceled run has not returned from the Backup directory. |
| `last_attempt` | The time, the result, the reason class, and the reason of the last run. |
| `last_confirmed` | The name, the snapshot time, the age in seconds, and the publication time of the newest confirmed Backup. |
| `skipped`, `not_run` | The count of runs that an active run skipped, and of runs that could not start. |
| `overdue` | True when the newest confirmed Backup is older than 2 intervals, when none exists 2 intervals after the start, or when a clock error exists. |
| `authority_omitted` | The reason that the last Backup has no authority, when the authority of the host is not usable. |
| `protected_archive` | The name of the protected Backup. |
| `unconfirmed` | The unconfirmed names. |
| `clock_error` | A Backup stamp more than one interval in the future. |
| `prune_failures` | The Backups that the last run could not delete. |
| `changed` | Confirmed names whose file is not the Backup that a run verified. The server keeps them. |

The result is `succeeded`, `failed`, or `not_run`.
The reason class is one of `browser_staging`, `unavailable`, `canceled`, `destination`, `directory_changed`, `archive_changed`, `space`, `clock`, `owner`, `state`, `staging`, `snapshot`, and `check`.
The `backup.status` and `backup.age_seconds` fields still show the Backup that a person requested.
The server also logs each published, failed, and skipped run with `component=backup`.

## Run with systemd

Install the supplied unit after the binary and persistent state are ready:

```sh
install -o root -g root -m 0644 deploy/systemd/beamers.service \
  /etc/systemd/system/beamers.service
systemctl daemon-reload
systemctl enable --now beamers.service
```

The unit always attempts to start; it does not gate on the database file existing.
A missing or damaged database makes `serve` enter its documented local recovery mode instead of the unit silently staying inactive, so the problem is visible at `/readyz` and in diagnostics rather than presenting as a service that never came up.
It sends `SIGTERM` to the Beamers process and gives it the 30-second budget configured with `--shutdown-timeout`, with `TimeoutStopSec=35s` as the platform kill deadline that budget must fit inside.
`MemoryMax=4G` leaves half of the [reference hardware](adr/0031-set-v1-capacity-envelope.md)'s 8 GB for the OS and other host processes while still covering the rated capacity envelope; a unit that exceeds it is killed rather than pushing the host into swap or OOM-killing something else.

Because the unit carries no readiness awareness of its own, add an external watchdog that polls `/readyz` on a companion timer unit and pages an Administrator on sustained failure, rather than restarting blindly:

```sh
#!/bin/sh
# beamers-watchdog.sh, invoked by a companion .timer unit.
systemctl is-active --quiet beamers.service || exit 0
curl --fail --silent --show-error --insecure --max-time 2 \
  https://127.0.0.1:8443/readyz && exit 0
STATE=/run/beamers-watchdog.count
COUNT=$(( $(cat "$STATE" 2>/dev/null || echo 0) + 1 ))
echo "$COUNT" >"$STATE"
[ "$COUNT" -ge 3 ] || exit 0
echo 0 >"$STATE"
logger -t beamers-watchdog "readiness failed 3 consecutive checks; check for recovery mode before restarting"
```

The `systemctl is-active` guard keeps the watchdog from fighting an Administrator's intentional `systemctl stop beamers.service`, for example during an offline restore.
The consecutive-failure counter keeps one slow probe from restarting a healthy process.
Recovery mode fails `/readyz` by design.
Restarting does not repair a missing or damaged database.
Alert an Administrator to diagnose and restore it.
Beamers does not implement `sd_notify` watchdog pings; systemd's own `Restart=on-failure` only reacts to the process exiting, not to a running-but-unready process.

## Run with Docker Compose

Load the externally obtained image without contacting a registry:

```sh
docker load --input beamers-image-linux-amd64.tar
cp .env.example .env
```

Edit `.env` with the loaded image tag and absolute certificate paths.
Compose runs as UID and GID 65532, so give that identity read access to the dedicated certificate copies without making the private key generally readable.

Initialize the named volume once:

```sh
docker compose run --rm --no-deps beamers \
  init \
  --data-dir=/var/lib/beamers/data \
  --attachments-dir=/var/lib/beamers/attachments
docker compose run --rm --no-deps beamers \
  bootstrap --data-dir=/var/lib/beamers/data
```

Start only the already loaded image and wait for readiness:

```sh
docker compose up --detach --pull never --wait
```

The named `beamers-data` volume is authoritative installation storage.
Do not run `docker compose down --volumes` unless intentionally destroying the installation.
The image declares the same volume so an ad hoc container does not write authoritative state into its disposable layer.

Compose uses an exec-form entrypoint, leaves Beamers as PID 1, sends `SIGTERM`, and enforces `stop_grace_period: 35s` as the platform kill deadline around the process's own 30-second `--shutdown-timeout`.
`mem_limit: 4G` matches the systemd profile's bound: half of the [reference hardware](adr/0031-set-v1-capacity-envelope.md)'s 8 GB, leaving headroom for the host while covering the rated capacity envelope.

Compose's `healthcheck` only affects `docker compose up --wait` and `docker ps` status; Compose does not restart a container that is running but reports unhealthy.
An installation that stops passing `/readyz` while the process keeps running needs an external watchdog (a host-level `docker inspect --format '{{.State.Health.Status}}'` poll, or a systemd unit wrapping Compose) to notice and act; do not assume `restart: unless-stopped` alone covers this case, since it only restarts a container that has exited.
Apply the same care as the systemd watchdog above: require several consecutive unhealthy checks before restarting, and recognize that recovery mode reports unhealthy by design and needs an Administrator to restore, not a repeated `docker compose restart`.

### Recover a Docker deployment locally

A storage failure inside the container does not present as a normal HTTP error; `beamers serve` reports recovery mode in its logs and listens only on `127.0.0.1` inside the container, so the published port stops answering and the health check fails.
Use `docker compose exec beamers sh` to inspect logs or run read-only diagnostics while the container keeps running.
`serve` holds an exclusive lock on the installation for as long as the container runs, including while it is in recovery mode, so `restore preview` and `restore apply` cannot run inside that same running container: both need the same lock and fail with an in-use error.

Stop the service before cutover, then run the restore as a one-off container against the named volume, the same pattern used for `init` and `bootstrap`:

```sh
docker compose stop beamers
docker compose run --rm --no-deps beamers \
  restore preview \
  --input=/var/lib/beamers/BACKUP.zip \
  --data-dir=/var/lib/beamers/data
# review the printed plan, then apply the journal path it reports
docker compose run --rm --no-deps beamers \
  restore apply \
  --journal=/var/lib/beamers/data.beamers-restore.json \
  --acknowledge-replacement
docker compose up --detach --pull never --wait
```

The container image is read-only outside the mounted `beamers-data` volume and `/tmp`, so recovery commands can only write inside `/var/lib/beamers`, matching what a restore or export needs.

## Back up and restore configuration

Each successful service start records an allowlisted non-secret receipt of its effective configuration in `.beamers-service-configuration.json` in the data directory.
The receipt has version 2.
It records the listeners, the TLS settings, the self-signed mode and its names, the trusted proxies, the insecure-mode flags, the storage paths, and the shutdown timeout.
It also records the settings of the scheduled Backup when `--backup-dir` is set.
Without `--backup-dir`, those fields are empty.
In self-signed mode, the receipt records the names of the server certificate, also the default names when you give no `--tls-name`.
The default names include the hostname and the addresses of the host.
So a Restore onto another host shows a `tls_names` difference, and the apply needs `--acknowledge-configuration-differences`.
Native, systemd, and Compose Backups include that receipt in the versioned archive manifest and verify its SHA-256 digest.
The receipt contains configured TLS file paths but never certificate or private-key contents.

An offline Backup uses the configuration from the last successful service start.
Restart Beamers after changing host deployment configuration so the receipt reflects the effective settings before creating a Backup.

Restore preview reports differences between the archived configuration and the target host configuration.
The supplied data and Attachment Store destinations are explicit path mappings.
Other unavailable paths or behavior differences require `--acknowledge-configuration-differences` when applying the prepared Restore.
Before cutover, an Administrator may explicitly cancel an intact prepared Restore through `restore cancel` or `/admin/restores/cancel`.
Restore does not rewrite native arguments, systemd units, Compose files, the certificate and key files that you give with `--tls-cert` and `--tls-key`.
Restore writes the certificate and the key of the local certificate authority into the `tls` directory of the restored data directory, as "Back up and restore the authority" shows.

Beamers writes and reads archive format 3.
Restore enforces these fixed archive limits before decompression:

- The compressed archive must not exceed 65 GiB.
- The archive may contain one manifest, one database, at most one authority entry, and at most 32,768 Attachment entries.
  The authority entry does not count against the Attachment limit.
- The manifest and each Attachment must not exceed 64 MiB.
- The authority entry must not exceed 64 KiB.
- The database must not exceed 64 GiB.
- All expanded entries together must not exceed 128 GiB.

After decompression, Restore also checks that the certificate and the key of the authority entry each do not exceed 16 KiB.
The same limit applies to each file of the `tls` directory.

Verification and extraction honor cancellation and deadlines.
A preview that fails removes its private staging data.
An apply that fails before it moves a file keeps the prepared journal and its private staging data.
Apply the Restore again, or cancel it.

### Move from archive format 2 to format 3

This version reads only archive format 3.
It refuses a format 2 Backup with an error that names both versions.
An earlier version reads only format 2.
It cannot read a Backup of this version, and that includes the Backup that this version makes before an upgrade.

Before you replace the last binary that reads format 2, do these steps with that binary:

1. Make a Backup and keep it.
2. Keep a copy of `.beamers-service-configuration.json` from the data directory, if the file exists.

This version writes receipt version 2, which an earlier version refuses.
This version still reads a receipt of version 1.
To run a Restore with the earlier binary later, do these steps first:

1. Move the receipt of version 2 out of the data directory.
2. Put the copy of the old receipt back.
   If there was no receipt, leave none.
3. Run the `restore` command of the earlier binary.

A Restore that an earlier version prepared and did not apply stays in place after the upgrade.
This version can recover it and cancel it, but it cannot apply it.
The apply stops with the error about the archive format.
The Backstage installation page shows that an earlier version prepared the Restore.
Cancel it with `restore cancel` or on that page, then prepare the Restore again from a Backup of format 3.

## Recover Administrator access

Use these commands when no Administrator can sign in, or when a second Account needs Administrator authority.
Run them as the user that owns the data directory, which is the user that runs the service, or as root.
No other user has host authority.

```sh
sudo -u beamers /usr/local/bin/beamers admin recover \
  --data-dir=/var/lib/beamers/data --account=ada
```

The command prints a setup token once, and it does not set a password.
The token works once, for 15 minutes.
Open `/host-setup` on the Crew Interface, enter the token, and set a new password.
This replaces each credential of the Account and signs out each of its sessions.
Run the command again if the token is lost: the new token replaces the old one.

Add `--create` to make a new Administrator Account with that handle.
To give Administrator authority to an Account that exists, run `beamers admin grant` with the same options.
An Administrator who can sign in does not need the host for this.
The Accounts table in Backstage administration has a link to make an Account an Administrator, and a link to remove that authority.
Each change asks the Administrator to authenticate again.

The commands work while the service runs and while it is stopped.
A running service accepts them on the Unix-domain socket `host.sock` in the data directory, and it reads the user of the caller from the kernel.
On a platform other than Linux, or when the path of the socket is too long for the platform, stop the service first.
With Docker Compose, run the command in the service container with `docker compose exec`, as the user of the service.

Beamers refuses both commands while storage is degraded or the installation is in Maintenance Mode.
Restore first.
A Restore invalidates each setup token that was issued before it.
Each command writes an Audit Entry and a Command Receipt that name the host and the numeric operating-system user.
Beamers also refuses the commands, when the service is stopped, while a Restore or an upgrade is prepared and not finished.

## Readiness and shutdown

- `/livez` proves the process is alive.
- `/readyz` proves the installation can accept normal work.
- Startup is complete only after `/readyz` succeeds.
- Readiness becomes unavailable immediately when shutdown begins.
- `/diagnostics`, and `/debug/pprof/` when `--pprof` is set, answer without a sign-in only on a loopback listener, and only to a client on the same host that connects directly.

A reverse proxy on the same host also connects from a loopback address.
Beamers refuses the unauthenticated diagnostics when the peer is a configured `--trusted-proxy` or when the request carries a forwarding header such as `X-Forwarded-For`.
Configure the proxy to add that header, or to refuse `/diagnostics` and `/debug/pprof/`.
An Administrator reads the same details at `/admin/diagnostics` after a sign-in.

A custom service manager must pass its actual graceful-stop budget through `--shutdown-timeout`.
Do not add a sleeping pre-stop hook: it consumes the platform budget before Beamers receives the signal.

## Upgrade offline

Beamers never discovers, downloads, installs, or restarts for an upgrade.
The operator owns each step:

1. Verify the new artifact and preserve the prior binary or image.
2. Install the new binary at a distinct versioned path, or load the new image and select its tag in `.env`.
3. Stop Beamers and confirm the old process exited.
4. Point `/usr/local/bin/beamers` at the new versioned binary when using direct or systemd deployment.
5. Start the new artifact.
   A known safe migration creates and verifies its Backup, stages and validates the new state, and completes automatically.
6. If the new artifact requires approval, use its authenticated Administrator Maintenance Mode at `/admin/upgrade`.
7. Require `/readyz` to succeed before returning the installation to service.

The `beamers upgrade preview` and `beamers upgrade apply` subcommands use host operating-system authority.
Reserve them for recovery when the installation cannot authenticate an Administrator safely.
Run these commands from the verified new binary, or through Compose after selecting the verified new image, so the command knows the target migration.

If validation fails and the migration is not reader-compatible with the prior version, restore the verified pre-upgrade Backup with the prior binary or image.
The prior binary must read the archive format of that Backup.
See "Move from archive format 2 to format 3".
Version one has no down migrations.

## Build release artifacts

Create a `docker-container` builder, then run the release build:

```sh
docker buildx create \
  --name beamers-release \
  --driver docker-container \
  --use
SOURCE_DATE_EPOCH="$(git log -1 --format=%ct)" \
  scripts/build-release.sh VERSION
docker buildx use default
docker buildx rm beamers-release
```

The builder fixes Linux AMD64, disables CGo, removes local paths and volatile Go build metadata, pins container inputs by digest, and emits checksums for the binary, OCI archive, and loadable Docker archive.
