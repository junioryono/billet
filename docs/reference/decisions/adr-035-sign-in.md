# ADR-035: Signing in with a sign-in GitHub App, sessions as hashes, and trust in a configured issuer

Proposed, 2026-11-29. Issue #969. The GitHub behaviour it rests on was measured on 2026-11-29 for a member of the served organisation ([the sign-in record](../records/sign-in.md)); what GitHub answers a person outside it is still to be measured, and this stays proposed until it is.

## Context

A person must sign in to a control plane before the app (#519), the API ([ADR-034](adr-034-control-plane-api.md)) or the MCP server (#517) can act for them. Until now nobody signed in: an operator was whoever held a shell on the controller's host. billet must never handle a password, must decide what a person may see from what GitHub says of them, and must refuse whenever GitHub could not be asked.

## Decision

### Which registration signs a person in

**A sign-in GitHub App of the deployment's own, with user authorisation only.** It has a client id and a client secret, asks for Metadata read-only and nothing else, holds no private key, and is installed on all of every owner's repositories the deployment serves, or on the one repository it serves. Metadata must be chosen explicitly: an App with no permission at all installs with no repositories and offers no choice of them, so a person would see nothing through it (measured 2026-11-29). GitHub's settings page says a key must be generated before installing; it need not be, and a sign-in App never generates one. A person signs in through it with the authorization code flow and PKCE, and the control plane asks GitHub, with the person's own user token, which repositories they may see through its installations (`GET /user/installations`, then each installation's repositories): GitHub's intersection of what the App is installed on and what the person has access to.

**Not the runner App.** A deployment has one runner App per target, so a person would consent once per target; the runner App's client secret is discarded at creation (`App.Forget`); ADR-017 already refused to widen the runner App for workspaces; and on a deployment whose installation tokens come from a broker (ADR-025) the runner App's credentials are the broker's, while the sign-in App needs none of them.

**Not an OAuth App.** Seeing whether a person may read a private repository through an OAuth App needs the `repo` scope, which grants far more than reading, and an organisation can block OAuth Apps outright.

**Who may sign in.** A person who sees at least one served repository. Anyone else is refused, and nothing is written for them. For a repository target on a personal account (ADR-011) the rule is the same: the App is installed on that one repository, and a person sees it when GitHub lists it for them.

**A list is read whole or not at all.** Every page of installations and repositories is read; a page that fails, a list that ends short of or past the total GitHub stated, or more repositories than one read takes refuses the sign-in (could-not-tell, or too many to read at once), never a shorter scope.

### Sessions

**What the browser holds, and what the ledger keeps.** A session is a 256-bit random token in a `__Host-` cookie, `HttpOnly`, `Secure` on an https origin and `SameSite=Lax`; its CSRF token is a second, in the one cookie the app's script may read. The ledger keeps the SHA-256 of each, a separate random id an operator lists and revokes by, who the session is for and when it expires (migration 86), so a copy of the ledger signs nobody in. The sign-in's state, PKCE verifier and nonce travel in a short-lived cookie this process sealed, so nothing is written before consent, and a callback this process did not begin is refused before anything is asked of GitHub.

**No person's GitHub credential at rest.** The person's user token, and its refresh token, are held only in the controller's memory, keyed by session. A refreshed token is kept the moment GitHub issues it, since a refresh token is good for one refresh. After a restart or a takeover the session's row still stands but this process holds no token for it, so the person is asked to sign in again; GitHub re-approves an App the person already authorised without a prompt (measured 2026-11-29), and asks again only after the person revoked it. Sessions surviving a restart would need the token at rest, encrypted under a key the standby can read, and that is not worth its key lifecycle yet.

**What a person may see is read again.** Once a grant is older than `authorization_recheck` (default 5 minutes) the next request reads it again from GitHub, with concurrent requests of one session sharing one read. A narrower answer narrows the grant and ends every request and stream the wider one authorised. GitHub refusing the person's token, or the person now seeing nothing served, ends the session. A read GitHub does not answer refuses that request and keeps the session, since could-not-tell says nothing of the person, and the next requests for 30 seconds are refused the same way without asking again.

**Expiry, sign-out and revocation.** A session lasts at most `session_lifetime` (default 12 hours). Signing out ends it. `billet sessions revoke` ends one, a subject's or every session from the controller's host, writing the ledger beside the running control plane. The edge reads the session's row at every request, so an ended session is refused on its next one wherever it was ended; and every request's context derives from its grant, which a watch ends when its session's row says it ended, so a revoked session's open requests and streams on the controller end too (ADR-017's "authorisation lasts as long as it holds"), within the watch's two-second cadence. The watch reads the ledger only while this process holds a grant, and reads again the last 30 seconds of ends so that one stamped by another host's clock or committed late is not missed. Thirty seconds after its last check finished it also checks every session it holds against those still standing in the ledger, so an end stamped further behind, or committed later than that, still ends what the session authorised; a long list of sessions is read over several looks, and a read that failed ends nothing.

### Trusting a configured issuer

**Generic, and static.** `server.edge.oidc` names OpenID Connect issuers the control plane trusts; no provider is named in this repository. A program presents a token one of them signed as a bearer token; a person signs in through one in a browser when it is given a client. What a subject it vouches for may see is the issuer's static grant (organisations served whole, repositories served), optionally limited to subjects carrying a required claim; it can only narrow what the deployment serves, and anything finer (roles, group mapping, SAML, SCIM) belongs in `ee/`.

**Verification.** The issuer's discovery document is read over https and must name the issuer exactly; its keys are read through it, kept for an hour so a key the issuer removed stops being trusted, read again for an unknown key at most once a minute, and not asked for again for 30 seconds after a read failed. Each key is read once, by its exact member names: one that does not parse (no kty, an EC or OKP key with no curve, a member its type reads that is not a string, a member written twice in any case, or material of a kind this package verifies with that is not well formed) is could-not-tell for a token naming it, and for a token naming no key, and is read again on the same schedule as a key the issuer does not publish; one whose name cannot be read leaves the whole set unread. Two keys published under one kid are could-not-tell for a token naming it too, whichever comes first. A key not for signing, or of a type or curve this package does not use, is simply not one, judged before anything else of it, a member written twice included. A panic reading the issuer is could-not-tell and is backed off from like any failed read. A token is accepted only signed by RS256, ES256 or EdDSA with a key of the matching kind, with its issuer exactly the configured one, its audience (the configured audience for a bearer token, the client for an ID token, with `azp` when it names a party), its expiry and not-before within a minute's leeway, a subject, and the required claim. A token naming an issuer that is not configured is refused before anything is asked of anyone. An issuer that could not be asked refuses the request as could-not-tell. A browser session through an issuer ends no later than its ID token.

## Measured, and still to measure

[The sign-in record](../records/sign-in.md) holds each answer with its date. Measured on 2026-11-29, for a member of the test organisation:

- the repositories GitHub lists through the installation are all the organisation's, private and public, with a `total_count` that agrees; a sign-in App with only metadata cannot read a membership (403), so the installation's repositories are the scope, as decided above;
- the authorize endpoint enforces `code_challenge`: an exchange with the wrong verifier is a 400 naming `invalid_grant`, which billet reads as a refusal, not as could-not-tell;
- a user token lasts 8 hours and its refresh token about 181 days; a refresh rotates both and revokes the access token it replaces, and a spent refresh token is a 200 naming `bad_refresh_token`;
- a second authorisation after consent returns without a prompt;
- a revoked user token is 401 on every read.

Still to measure, with an account outside the organisation: what `GET /user/installations` and its repositories answer a non-member and an outside collaborator on one repository.
