# Federate with OpenID Connect providers

Status: accepted, implemented.
Amends ADR-0054 and ADR-0066.

An installation can configure PeeringDB and other OpenID Connect providers beside SceneID.
An Account can sign in, link an identity, and give an Administrator proof through each of them.

ADR 0054 keys a Federated Identity by provider and subject, and SceneID was the only provider.
A provider ID is a name that the host operator chooses, so two installations, or one installation over time, can give one ID to different issuers.
An OpenID Connect provider also has its own rules for the ID Token, the nonce, and the time of authentication.

## Provider model

Each provider is an adapter behind one interface.
The SceneID adapter keeps its OAuth2 flow, its `basic` scope, its client authentication in the header, and its profile request.
It sends no PKCE challenge and no nonce.
The generic OpenID Connect adapter uses the authorization code flow with PKCE (S256), a nonce, and the scopes `openid` and `profile`.
PeeringDB is a preset of the generic adapter with the fixed ID `peeringdb` and the fixed issuer `https://auth.peeringdb.com/oauth2`.

The host operator configures each provider on the host, as ADR 0054 decides.
SceneID and PeeringDB use their own flags.
A generic provider uses one JSON file for each provider, given with the repeatable `--oidc-provider` flag.
Each client secret stays in a file of its own.
The server refuses to start when two providers have the same ID, a generic provider uses a reserved ID or the SceneID issuer, or two providers have the same issuer.

Each provider has one callback path, `/auth/federation/<id>/callback`.
Each flow has its own cookie, and the server stores the purpose of the flow when the flow starts.
The purpose is sign-in, link, or proof, and the callback acts on the stored purpose only.
Only a sign-in can create an Account or a session.

## Identity key

A Federated Identity is keyed by the issuer and the exact subject.
The provider ID is metadata of the link.
A rename of a provider ID keeps each identity.
A provider whose issuer changes is a new set of identities.
SceneID uses the fixed issuer `https://id.scene.org`.

The OpenID Connect adapter keeps the subject exactly as the ID Token gives it, and does not trim it.
The `sub` claim must be a string that is not empty.
Beamers never links an identity by its email, its display name, or its Account Handle.
The display name is used only when the identity creates an Account.

## ID Token

The adapter accepts an ID Token only when all of these conditions are true:

1. The `iss` claim is the configured issuer, character for character.
2. The `aud` claim contains the client ID.
3. When `aud` has more than one value, or when `azp` is present, `azp` is the client ID.
4. The claims `iss`, `sub`, `aud`, `exp` and `iat` are present.
5. The `exp` claim and the `nbf` claim pass with 60 seconds of clock skew.
   Each date claim is between 1970 and the end of the year 9999.
6. The `nonce` claim is the nonce of the flow.
7. The signature uses RS256, ES256 or EdDSA, and the provider advertises that algorithm.
8. No claim name differs from a checked claim only in case, such as `AUD`.

The discovery document must name the configured issuer exactly, and it must advertise PKCE with S256.
When the authorization response has an `iss` parameter, it must name the issuer.
When the provider advertises that parameter, the response must have it.

## Proof time

An OpenID Connect proof sends `prompt=login` and needs the `auth_time` claim.
The proof expires at the earlier of two times: five minutes after the callback, and five minutes after `auth_time`.
An `auth_time` more than 60 seconds in the future refuses the proof.
A proof that expires at the time of the callback, or before it, is refused.
A refused proof records nothing.
A sign-in never records a proof.

A SceneID proof keeps the rule of ADR 0066.
SceneID gives no time of authentication, so its proof expires five minutes after the callback.
A proof without a time of authentication is refused for each other issuer.

The authority page offers a proof through each configured provider whose issuer matches an active Federated Identity of the Administrator.
An identity of a provider that is no longer configured offers no proof.

## Limits

Each pending flow expires after 10 minutes.
Sign-in flows and flows of a signed-in Account use two separate pools.
The sign-in pool holds 1024 flows, with at most 16 for one client address.
The other pool holds 256 flows, with at most 8 for one client address.
When a pool is full, the server refuses the new flow with status 429 and does not remove a flow that has not expired.
A flow keeps its place in the pool until its callback ends, so the pools also limit the callbacks that run at the same time.

A callback without the binding cookie of its state counts nothing, so a page of another site cannot use up the budget of a visitor.
The server checks the limits when a callback starts, and it counts a failure only when it knows that the callback is rejected.
A rejected callback has a state that is unknown or expired, a binding that does not match, a token request that the provider refuses with status 400, an ID Token that fails validation, or a purpose that is refused, such as a link or a proof without the session that started it.
A status 400 does not count when its OAuth error is `invalid_client`, `unauthorized_client`, `temporarily_unavailable` or `server_error`, because the request of the client did not cause it.
It counts in the authentication failure limit of the client address, which local sign-in also uses.
It also counts in a federation limit of 5 failures for each client address.
These do not count:

- A sign-in that the person cancels.
- A network failure, a timeout, a redirect, or a response that is too large.
- Any other status of the token endpoint, such as 401, 403, 429, a redirect or a server error.
- Any failure to get the key set.
- A SceneID profile request that does not return status 200.

A callback that completes its purpose resets the federation limit of the client address.
Callbacks that are still running do not count, so the pools of pending flows and the binding cookie limit them.
A key set can hold keys of a type that Beamers does not support, and those keys are ignored.

Discovery happens when a provider is first used, and not at startup.
One discovery runs at a time for each provider, and the result is shared.
After a failed discovery, the provider is unavailable for 5 seconds, and the time doubles to at most 5 minutes.
Begin at an unavailable provider gives status 503, and the other providers continue to work.
Each request to a provider has a 5-second timeout, and each response body is at most 256 KiB.
No request to an OpenID Connect provider follows a redirect.
The code exchange is never retried.

## Not promised

A provider that does not send `auth_time` cannot give an Administrator proof.
Beamers does not send `max_age`.
Beamers does not discover a provider again after a successful discovery while the service runs.
A restart reads the discovery document again.

The browser certification does not cover the provider pages and forms that this decision adds.
The acceptance tests cover them for version one, and the certification adds them in version 1.0.1.

Beamers does not support a database from before this decision.
Pre-v1 schema changes regenerate the baseline migration, as ADR 0034 decides.
