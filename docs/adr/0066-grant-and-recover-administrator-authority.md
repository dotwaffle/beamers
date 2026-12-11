# Grant and recover Administrator authority

Status: draft, not yet implemented.
The owner made the decision.
The guarantee, the limits and the open points await review.
Amends ADR-0011, ADR-0013 and ADR-0054.

A host command grants Administrator authority to an Account and recovers an installation in which no Administrator can sign in.
An Administrator can grant and revoke Administrator authority for other Accounts in Backstage.

Bootstrap is the only way to create an Administrator today, and it creates one.
Bootstrap refuses when any active credential exists in the installation, including the credential of a self-registered attendee.
Nothing grants Administrator authority to a second Account.
An installation whose one Administrator loses the credential has no recovery short of a database edit, which contradicts the recovery that ADR 0054 describes.

## Guarantee

A person with shell access to the host can always restore Administrator access, whatever Accounts exist.
An installation can have more than one Administrator.
Beamers refuses to revoke or disable the last Administrator.
Each grant, revocation, and host recovery writes an Audit Entry that names the actor, and a host recovery is attributed to the host.

## Not promised

Beamers does not protect an installation from a person with shell access to the host.
That person can already read and replace the database.
Administrator authority still gives no implicit Event Grant, as ADR 0013 decides.

## Limits

The host commands work on the data directory, so they need the same access as Backup and Restore.
A host recovery issues a one-time setup token with a short lifetime, and does not set a password itself.

## Open points

- Whether the host commands can run while the service runs.
- Whether an Administrator needs to authenticate again before a grant or a revocation.
