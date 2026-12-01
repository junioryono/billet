# ADR-044: Applications: principals and API keys for programs that call billet's API

Accepted, 2026-12-01. Issue #1025, building on [ADR-035](adr-035-control-plane-api.md) (the edge and its API) and [ADR-041](adr-041-workspaces-for-their-owners.md) (the edge's own tokens). Built: applications, their keys and quotas in the ledger, the key at the edge, `GET /api/v1/application`, the quota rule and its refusal, and `billet applications`. The routes a key's scopes open (browser sessions #1022, contexts #1023, the live view #1026, events #1028) arrive with those issues, on what this record builds.

## Context

The edge authenticates people: a GitHub sign-in, an issuer's subject, and the tokens a person approves for a client acting for them (ADR-041). Browser sessions and contexts are called by programs instead: an operator's own application backend, starting a browser for one of its end users, driving it, and handing that end user a live view. Such a program is nobody. It has no GitHub account and no person to approve it, and what it may do (start sessions, keep contexts, read events) is a different shape from what a person may see. It needs an identity of its own, credentials it can hold for months in a backend's secret store, a bound on what it may consume, and a way for an operator to cut it off that also ends what it has running.

## Decision

### An application is a principal of its own

**An application is registered by an operator, with a name and an owner.** The owner is one of the GitHub accounts the deployment serves (an organisation target's organisation, or a repository target's owner), recorded by GitHub's numeric id beside its login and type, for the reason migration 88 records: a login can be renamed and taken. `billet applications create --owner` reads the id with an installation token of the target that serves the account (`GET /users/{login}`, never following a redirect), and refuses an account the deployment does not serve before GitHub is asked anything. A name is unique among the applications that stand.

**A request an application's key authenticates is the application's, and counts as no person.** Its principal is of kind `application`, carrying the application's id and the key's id, and answers no GitHub id. Every route that acts for a person refuses it (`/api/v1/session`, the jobs, every workspace route, attach, a preview), and every route that acts for an application asks `api.RequireApplication` and scopes what it reads or writes by the grant's application id alone, never by anything the request says.

**Registration is the operator's, on the controller's host.** An organisation's admin was also to be able to register one, and nothing billet holds proves one: measured on 2026-11-30 ([the workspace secrets record](../records/workspace-secrets.md)), the membership read needs the organisation's Members permission, which neither the workspaces App nor the sign-in App holds, the member check redirects, and the admin listing answers an empty list, which billet reads as could-not-tell and never as no. Adding `members: read` to the sign-in App is a permission change of its own that this record does not make; the admin's path waits for a proof, as ADR-043's organisation secrets do.

### Keys

**A key belongs to one application, carries scopes, and is shown once.** A key is `bak_` and 256 random bits as base64url; the ledger keeps its SHA-256 (migration 97) and nothing else of it, as it keeps sessions and the edge's tokens, so a copy of the ledger authorises nobody. `billet applications keys create` prints it once, alone on stdout so it can be piped to where it goes, with a warning on stderr that it is never shown again. A key is listed by its prefix, `bak_` and eight of its characters (48 of its 256 bits, which leaves 208 out of reach), so an operator can match a leaked key to its row. A key may carry an expiry, and has none by default, as an API key a backend holds usually does; an application holds at most twenty standing keys, counted in the transaction that makes one, so a rotation that never revokes the old key is told so.

**Scopes are a closed set, fixed when the key is made.** `browser:contexts` (an application's saved browser state, #1023), `browser:sessions` (starting and ending its browser sessions, #1022), `browser:live-view` (minting the short-lived view a session's end user is given, #1026) and `events:read` (its events, #1028). The edge reads them again from the row at every request: a scope this billet does not know grants nothing, and a row carrying one is no key it made.

**A key is the API's alone, and an application's key, never a person's token.** It is presented as `Authorization: Bearer bak_...` (RFC 6750 section 2.1: "the client uses the "Bearer" authentication scheme to transmit the access token", read 2026-12-01), only at `/api/v1`: MCP refuses it before anything is read, since MCP acts for a person. A key's refusal carries no OAuth challenge, because no person is asked. A key is never in a URL (RFC 6750 section 5.3: "Bearer tokens SHOULD NOT be passed in page URLs"), never in an argument (`keys revoke` takes a key's id or prefix, or the key itself on stdin), and never in a log; `bak_` joins the prefixes the preview edge strips from every request before a guest sees it (ADR-040), so a key an application's page sends to a workspace's preview never reaches the workspace.

**Off unless `server.edge.applications` asks for it.** Absent, a `bak_` key is a bearer token nobody vouches for, answered 401, and no route changes. The commands work either way and say when the edge does not yet take keys. An edge serves only with a sign-in configured (GitHub or an issuer), so an edge for applications alone is not a configuration billet takes: an operator names the sign-in its people use, or an issuer nobody signs in through.

### Revocation ends what a key authorised

**A key's row is read at every request,** so a revoked key, a key whose application was removed and an expired key are each refused on their next request. **What a key is running ends too.** Every grant a key authorises is held under the key's id for as long as its request runs (`holdForKey`, the one way a key's grant is held, which #1022's CDP stream and #1026's view stream use too), and the edge's watch reads the keys revoked since it last looked every two seconds, with a thirty-second overlap for a revocation stamped by another controller's clock or committed later than its stamp, and every thirty seconds reads the row of each key that has a request in flight, so an end the look missed is still found. The watch's reads of keys are the same two reads that end a revoked token's requests (ADR-041), one mechanism over two sources, with a phase and a budget of its own, so an edge that mints no tokens still ends what a revoked key runs. The bound on ending an open stream is therefore the watch's interval (two seconds) when the look sees the revocation, and the reconciliation's (thirty seconds) when it does not. A revocation ends streams only: it releases no browser session's compute, which ends by its own release or timeout (#1022).

**Removing an application ends it for good.** Its row is kept with when and by whom, every key of it is revoked in the same transaction, and its name may be used again. What it owns elsewhere (its contexts' data keys, which #1023 crypto-shreds) is ended by those features on top of this one.

**When a key was last used is kept, at most once a minute.** The edge writes `last_used_at` off the request's path, at most once a minute a key and at most eight writes at once, so a key's use is not a ledger write a request; an operator reads it in `keys list` to tell a dead key from one in use before revoking it. It decides nothing. Who used a key for what is #1029's audit.

### Quotas

**Each application has three quotas:** the browser contexts it may keep, the browser sessions it may hold at once (counted until each one's compute is proved gone, so a burst of releases cannot overcommit), and the sessions it may start in any minute. They start at the operator's defaults (`server.edge.applications.defaults`; built in, 1,000 contexts, 5 sessions at once and 30 a minute), and `billet applications quota` raises or lowers one up to the operator's ceilings (built in, 100,000, 1,000 and 600), which no configuration may set past billet's own bounds.

**One rule admits against them, in the transaction that writes what it admits.** `application.Quotas.AdmitSession` and `AdmitContext` are the rule; #1022 and #1023 count what an application holds in the transaction that records a session or a context, so two requests at once cannot both pass a count one short of a quota. A refusal is `429 Too Many Requests` (RFC 6585 section 4: "the user has sent too many requests in a given amount of time", whose response "MAY include a Retry-After header indicating how long to wait before making a new request", read 2026-12-01) with the code `quota_exceeded` and a `quota` member naming which (`contexts`, `concurrent_sessions` or `sessions_per_minute`); the per-minute quota sends `Retry-After` in whole seconds until its oldest start leaves the minute, and the others none, since only something the application ends frees them.

### What is recorded

`application_events` records what was done to an application in the transaction that did it: registered, its quotas changed, a key made or revoked, removed, and by whom. Never a key and never a key's use, which is #1029's.

## Rejected

**Keys as rows of `edge_tokens`.** That table is a person's approval of a client: every row names a GitHub person, rotates a refresh token and expires within ninety days. A key names an application, is never refreshed and may never expire. One mechanism ends what either authorised (the held source); two tables keep what each is.

**A signed key.** A signed key holds until it expires whatever the ledger says, so a revocation would wait out its life, and its signing key would be one more secret with a lifecycle. An opaque key read at every request is refused at once.

**An organisation's admin proved through `members: read`.** It widens what the sign-in App may read for every person who signs in, for a registration an operator can make; revisited when a proof is measured.

**A last-used write a request.** A busy application would make every request a ledger write on the single writer slot the scheduler needs.

## Follow-ups

- The routes the scopes open: #1022 (sessions, which count against `concurrent_sessions` and `sessions_per_minute` and add 429 to their refusals), #1023 (contexts, against `contexts`), #1026 (the live view, whose view token records the key that minted it and is held under it), #1028 (events).
- #1029: an audit record of every key's use.
- An organisation's admin registering an application, once a proof exists.
