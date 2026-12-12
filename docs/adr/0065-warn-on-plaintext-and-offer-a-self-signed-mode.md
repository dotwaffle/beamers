# Warn on plaintext and offer a self-signed mode

Status: accepted, implemented.
Amends ADR-0030.

Beamers continues to accept Account sign-in, registration, recovery, Voting, and uploads over plain HTTP on the public interfaces.
It warns at startup and on each affected page when it does so.
A session that starts over plain HTTP never carries Crew authority.
Beamers adds a self-signed certificate mode for Crew devices and Displays, and documents how to get a publicly trusted certificate with a DNS-01 challenge.

ADR 0030 refuses Crew login and control over plain HTTP by default, and that stays.
It does not cover the public Account routes, which accept plaintext on each listener, with no warning.
The public sign-in also issues the same session that Backstage uses, so a session token that a network peer reads over HTTP works on a Crew route.
A venue with one volunteer and no certificate needs attendees to register and vote.
Refusal of those routes would leave such a venue with a read-only public site.

## Guarantee

Beamers has two session purposes, public and Crew, with different cookie names.
A public session gives the authority of an attendee: Favorite Sessions, Entries, uploads, and Votes.
A Crew session exists only after an authentication over HTTPS, or over a transport that ADR 0030 permits for Crew.
A Crew route accepts only a Crew session, so a public session gains nothing when its Account receives a grant.
The first-run setup and the redemption of a host setup token follow the Crew transport rules.
A cookie carries the Secure attribute on each request that is effectively HTTPS, with the trusted-proxy rules of ADR 0030.

When a non-loopback listener serves Account routes over plain HTTP, Beamers logs one warning at startup for each such listener.
Each HTML page for registration, sign-in, recovery, Voting, and uploads shows a visible warning when the effective scheme of the request is HTTP.
Streams, downloads, and JSON responses carry no warning.

With the self-signed mode, Beamers creates a local certificate authority and a server certificate with the standard library, and serves HTTPS without files from the operator.
The authority and its private key live in a directory under the data directory that only the service user can read.
The authority lasts ten years and the server certificate 90 days.
Beamers renews the server certificate itself when 30 days remain, and reports the expiry dates and each renewal failure in authenticated diagnostics.

A full-fidelity Backup holds the certificate and the private key of the authority as one item, with an integrity check, so a restored server keeps the trust of its devices.
A Sanitized Backup never holds the private key, and Restore refuses a sanitized archive that does.
After a Restore, Beamers issues a new server certificate for the configured hostname.

## Not promised

Plain HTTP gives no confidentiality.
A network peer at the venue can read passwords, public session cookies, and Votes that travel over it.
A person who uses one password for a public sign-in over HTTP and for Crew access has exposed that password, and the separation of sessions does not help.
A self-signed certificate does not work on an attendee phone without a browser warning, because the phone does not trust the local authority.
Beamers does not get or renew public certificates itself.

## Limits

The operator must install the local authority on each Crew device and Display.
A public certificate from a DNS-01 challenge needs a public domain name and internet access at issue and renewal, and none during the Event.
The insecure modes are host flags, not Administrator settings as ADR 0030 says.
Strict transport security applies only to a hostname that serves no plain HTTP, so an installation that serves both schemes needs two hostnames or no such header.
Each archive that holds the private key can sign a certificate that each enrolled device trusts.
When that key is exposed, the operator must create a new authority and install it on each device again, and the deployment guide must give that procedure.
The archive format gains the authority entry in the same change as the scheduled Backup of ADR 0063, so the format changes once.

## Implementation status

The session purposes, the warnings, and the self-signed mode are implemented.
The maintainer drew these lines during the implementation on 2026-12-12:

- A sign-in over a transport that permits Crew access starts one Crew session, and the public routes accept it.
  Those transports are HTTPS, a loopback listener, and plain HTTP with `--insecure-crew`.
  A sign-in over each other plain HTTP transport starts a public session.
- A public session can change the password, the Recovery Codes, the passkeys, and the SceneID link of its Account only when the Account holds no Administrator authority and no Event Grant.
  Credentials that a person set over plain HTTP before a grant stay exposed, as "Not promised" says.
- A listener with a trusted proxy logs no startup warning.
  The page warning still shows when the effective scheme is HTTP.
- The host flags are `--tls=self-signed` and the repeatable `--tls-name`.
  `--tls=self-signed` conflicts with `--tls-cert` and `--tls-key`.
  With no name, the certificate covers the hostname of the machine, `localhost`, and the non-loopback addresses of the host when the service starts.
- Only the authority is on disk.
  The server certificate and its key exist in memory, each start issues a new one, and a renewal writes no file.

A request from a loopback address, with no proxy headers and no trusted proxy, shows no page warning.

The Backup entry for the authority is implemented in archive format 3.
A Full-Fidelity Backup of a host with a usable authority holds the certificate and the private key of the authority as the entry `authority/bundle.pem`, and the manifest records its SHA-256 and size.
A Sanitized Backup never holds the entry, and Verify refuses a Sanitized archive that holds it or names it.
A Full-Fidelity Backup on a host whose authority files cannot be used succeeds without the entry and reports the reason.
A Restore keeps the authority of the host when the host has one, and installs the authority of the archive only when the host has none.
The Restore preview reports which authority the Restore installs.
When the old data directory had an authority, the copy that a Restore sets aside keeps the authority key until the operator deletes it.
