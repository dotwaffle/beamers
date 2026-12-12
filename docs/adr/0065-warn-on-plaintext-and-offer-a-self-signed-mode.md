# Warn on plaintext and offer a self-signed mode

Status: accepted, not yet implemented.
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
