# Warn on plaintext and offer a self-signed mode

Status: draft, not yet implemented.
The owner made the decision.
The guarantee, the limits and the open points await review.
Amends ADR-0030.

Beamers continues to accept Account sign-in, registration, recovery, Voting, and uploads over plain HTTP on the public interfaces.
It warns at startup and on each affected page when it does so.
Beamers adds a self-signed certificate mode for Crew devices and Displays, and documents how to get a publicly trusted certificate with a DNS-01 challenge.

ADR 0030 refuses Crew login and control over plain HTTP by default, and that stays.
It does not cover the public Account routes, which accept plaintext on each listener, with no warning.
A venue with one volunteer and no certificate needs attendees to register and vote.
Refusal of those routes would leave such a venue with a read-only public site.

## Guarantee

When a non-loopback listener serves Account routes over plain HTTP, Beamers logs a warning at startup that names the listener.
Each page that takes a credential over plain HTTP shows a visible warning.
Crew login, authenticated control, and Display connections keep the rules of ADR 0030.
With the self-signed mode, Beamers creates a local certificate authority and a server certificate with the standard library, and serves HTTPS without files from the operator.

## Not promised

Plain HTTP gives no confidentiality.
A network peer at the venue can read passwords, session cookies, and Votes that travel over it.
A self-signed certificate does not work on an attendee phone without a browser warning, because the phone does not trust the local authority.
Beamers does not get or renew public certificates itself.

## Limits

The operator must install the local authority on each Crew device and Display.
A public certificate from a DNS-01 challenge needs a public domain name and internet access at issue and renewal, and none during the Event.
The insecure modes are host flags, not Administrator settings as ADR 0030 says.
A full-fidelity Backup includes the private key of the local authority, so a restored server keeps the trust of its devices.
A Sanitized Backup omits it.

## Open points

- Where the local authority and its private key live.
- The lifetime of the generated certificates and how Beamers reports their expiry.
- Whether the session cookie carries the Secure attribute when a request arrives over HTTPS on a listener that also accepts plaintext.
