# Grant and recover Administrator authority

Status: accepted, partly implemented.
The host commands, the Host Setup Token and the last usable Administrator check are implemented.
The Backstage controls and their fresh authentication are not implemented.
Amends ADR-0011, ADR-0013 and ADR-0054.

A host command grants Administrator authority to an Account and recovers an installation in which no Administrator can sign in.
An Administrator can grant and revoke Administrator authority for other Accounts in Backstage.

Bootstrap is the only way to create an Administrator today, and it creates one.
Bootstrap refuses when any active credential exists in the installation, including the credential of a self-registered attendee.
Account recovery refuses the last Administrator.
Nothing grants Administrator authority to a second Account.
An installation whose one Administrator loses the credential has no recovery short of a database edit, which contradicts the recovery that ADR 0054 describes.

## Host authority

Host authority belongs to the operating-system user that runs the service, and to root.
While the service runs, it listens on a Unix-domain socket inside the data directory.
The socket accepts only a peer whose kernel-verified user is the service user or root.
A host command connects to that socket, and the service executes the command, so the installation lock is never bypassed.
When the service is stopped, the host command takes the installation lock and executes the command itself.
No service runs then, so the owner of the data directory stands for the service user: the host command accepts that owner and root.
It refuses while a Restore or an upgrade is prepared and not finished.
Each connection and each command has a deadline.

## Guarantee

On healthy, writable storage of a supported schema version, a holder of host authority can restore Administrator access, whatever Accounts and credentials exist.
An installation can have more than one Administrator.
Beamers refuses to revoke or disable the last usable Administrator.
A usable Administrator is an enabled Account with Administrator authority and at least one active credential.
One transaction checks the authority of the actor, the target, and the count of usable Administrators that remain, for a revocation and for a disable.

A host recovery is a flow of its own, separate from Bootstrap and from Account recovery.
It names an existing Account, or creates an Administrator Account when the operator asks for one.
It issues a one-time setup token and never sets a password itself.
The token is random, lives for 15 minutes, and is stored only as a digest.
One token can be outstanding for each target Account, and a new token replaces the old one.
Redemption replaces the credential and revokes the sessions of the Account in one transaction.
Beamers prints the token once to the terminal that ran the command, and never writes it to a log, an Audit Entry, a Command Receipt, or a URL.
A Restore invalidates each outstanding setup token.

An Administrator authenticates again before a grant or a revocation in Backstage.
The fresh proof uses any authentication method that the Account has, and it is bound to the session, the action, and the target.
A change of Administrator authority revokes the sessions of the target Account.

Each grant, revocation, host recovery, and redemption writes an Audit Entry, and so does each refused attempt.
A host command is attributed to the host, with the operating-system user, and not to the target Account.
Command Receipts gain the host as an actor for this purpose, and the baseline migration is regenerated as ADR 0034 requires.

## Not promised

Beamers does not protect an installation from a person who holds host authority.
That person can already read and replace the database.
A person with shell access under another user has no host authority.
Administrator authority still gives no implicit Event Grant, as ADR 0013 decides.

## Limits

While storage is degraded or the installation is in Maintenance Mode, Beamers accepts no change of authority, as ADR 0042 and ADR 0043 decide.
The operator must Restore first.
Beamers checks for degraded storage when a command that changes authority starts.
It holds no lock for that check, so an Emergency Alert and a session check never wait for such a command.
If storage degrades after the check, the command fails, or it commits immediately before the degradation.
The offline host command checks for an unfinished Restore or upgrade when it starts.
An operator who prepares a Restore at the same moment can lose the change of authority to that Restore.
A retry of a host command is matched by the Account handle, as ADR 0028 decides, and not by the Account identifier.
A redemption that names no known token, or that has an invalid password or Command ID, writes no Audit Entry.
The service leaves its socket file in the data directory when it stops, and the next service replaces it.
After a Sanitized Restore, an Administrator Account has no credential and does not count as usable until a host recovery gives it one.
