# ADR-045: A preview reaches its guest without the edge's credentials by where it is served, not by what is stripped

Accepted, 2026-12-02. Issue #1118, building on [ADR-040](adr-040-relay-channel-and-preview-edge.md) (previews), [ADR-036](adr-036-sign-in.md) (issuers and their assertions) and [ADR-044](adr-044-applications.md) (applications' keys). It demotes the stripping rules of ADR-040's amendment of 2026-12-01 to defence in depth.

## Context

A workspace's preview (ADR-040) is the owner's browser reaching a port of the owner's guest through the edge, on an origin of its own. The guest is untrusted: whatever reaches it in a request, its code can read and replay. A credential the edge accepts, reaching a guest, lets the guest act as the person, or as an application, on the control plane.

Until now the edge kept billet's credentials from a guest by a denylist of the places they sit: billet's cookies by name, Cloudflare Access's headers and cookies, `Authorization` read as a credential, and then, in #1025's reviews, a whole minted token in any field, the fields named like `authorization`, a configured issuer's assertion, and a trusted issuer's token in any field. Each of that PR's review rounds 5 to 8 found a place the list missed. The last addition, dropping any field or cookie holding a token whose issuer billet trusts, broke every application that signs its own people in at the same identity provider: its own token, issued for its own client, was dropped, and it saw a sign-in loop. It was reverted (#1125).

A design that kept the denylist but defined a credential by the edge's own acceptance (a minted token, a trusted issuer's token for the edge's audience, a configured assertion), read in every header field and cookie, was attacked before any code was written (2026-12-02), and it has no last case either, because what a third party forwards, and how, is not billet's to know. Two counterexamples hold at their source:

- **A front end forwards in fields and encodings of its own.** mod_auth_openidc passes the person's access token upstream in a field of its own: "The access token is passed in OIDC_access_token", and for the claims it passes, `OIDCPassClaimsAs` offers an encoding where "`base64url` applies base64url encoding" ([auth_openidc.conf](https://raw.githubusercontent.com/OpenIDC/mod_auth_openidc/master/auth_openidc.conf), read 2026-12-02). A field not named like `authorization`, or a reversible encoding of a token the edge accepts, is neither a credential's start nor a Basic credential to a scanner, and a scanner that read every field as a credential would drop the application's own.
- **The browser sends another service's cookie.** A service on the preview domain's registrable domain can set a session cookie on the parent domain that every preview host then receives; a request's `Cookie` field carries no `Domain`, so the edge cannot tell where a cookie came from, nor what encoding it holds (RFC 6265 section 4.2.2).

So the guarantee cannot come from inspecting a request. It comes from where a preview is served.

## Decision

### What billet guarantees

**billet's own credentials never reach a guest.** The control plane's session and CSRF cookies are `__Host-` cookies of its origin, and the configuration refuses a preview domain that shares a site with it, so a browser never sends them to a preview; the preview's own session cookie and the hand-off's proofs are billet's, read and removed by the edge before a request is forwarded. Tests hold each.

**A preview's sign-in broker hands an application's callback only the code flow's answer.** When the edge brokers an application's OAuth sign-in for a preview (ADR-040), the provider's answer reaches the application's callback with `code`, `state`, `error`, `error_description`, `error_uri` and `iss` (RFC 6749 sections 4.1.2 and 4.1.2.1, RFC 9207), and nothing else, each at most once: a parameter the code flow does not define (a token a provider adds to the query, `access_token` or `id_token` say) never reaches a guest's request target, and an answer that repeats one of the six is refused rather than handed to an application that might read either. The guarantee is on the names; a provider writes their values, `error_description` among them. The redirect to the callback carries an empty fragment of its own, so a fragment the provider's redirect carried is not inherited (RFC 9110 section 10.2.2) for the guest's script to read. The application's `state` is its own, set from the ticket the edge kept. OpenID Connect's `session_state` is dropped with the rest, so session monitoring through it does not work behind a preview.

### What the deployment must keep: the preview contract

Previews keep the edge's credentials from a guest when the deployment keeps three things, which the operating guide and `billet check` state:

1. **No identity front end covers the preview ingress.** A proxy that authenticates people (Cloudflare Access, an identity-aware proxy, oauth2-proxy, mod_auth_openidc) adds the person's credential to every request it forwards, in a form billet does not choose. It fronts the control plane's host, never the preview domain.
2. **The preview domain is outside every other service's cookie scope.** No service of the deployment's own sets a cookie on the preview domain or a parent of it; a domain kept for previews alone, as a user-content domain is, keeps it so.
3. **The edge's audience is never issued to a guest's application.** An application signing its people in at the same identity provider has a client of its own, so its tokens name its own audience, never the one the edge verifies (`server.edge.oidc[].audience`).

With the three kept, nothing a request to a preview carries is a credential the edge accepts, unless the client put it there itself, which is that client's choice (ADR-044 says a key is never in a URL).

### What the edge strips: defence in depth, not the guarantee

The edge still removes what it recognises before a request is forwarded, for a deployment that has not kept the contract, and names what it cannot recognise:

- every cookie and field billet names: its own cookies, Cloudflare Access's headers and cookies, and the header and cookie each configured issuer reads an assertion from;
- a whole minted token (`bat_`, `brt_`, `bdc_`, `bac_`, `bak_` and its 43 characters) in any field or cookie;
- in `Authorization` and every field named like it, a credential beginning with one of billet's prefixes at any length, a Basic credential's user or password holding one, and **a trusted issuer's token for the edge's own audience**: read unverified, its `aud` judged by the rule the verifier judges one by (a string equal to the audience, or a list holding it); a token naming a trusted issuer whose `aud` is absent or of another shape is dropped as could-not-tell.

It does not recognise, and so forwards: a credential in an encoding (base64url, percent-encoding), a token in a part holding other text beside it, a trusted issuer's token in a field not named like `authorization`, a cookie another service set on a parent domain, the request target and the body. Each is a breach of the contract, not something the edge can find.

**An application's own sign-in works behind a preview.** Its cookies, and its `Authorization` and every field it sets, pass unless they hold a credential the edge accepts: a token from the same identity provider for its own client names its own audience and reaches the guest. Until now any token of a trusted issuer in `Authorization` was dropped whatever its audience, which broke an application whose script sends its own bearer token.

**A breach of the contract is counted and said.** When a request to a preview carries what a front end adds (Cloudflare Access's fields or cookies, a configured issuer's assertion header or cookie, or a trusted issuer's token for the edge's audience in an authorization field), the edge takes it out and still serves the request: refusing would end every preview of a deployment whose front end covers the preview domain, which the stripping serves safely for the front ends it knows. It reads the request as the browser sent it, as it arrives at a preview host (whether it is then handed off, redeemed or proxied, and before the proxy takes out the hop-by-hop fields), and counts it by each reason it showed (`billet_edge_preview_stripped_total{reason}`, reasons `cloudflare_access`, `assertion` and `issuer_token`; a token whose audience cannot be read is dropped but not counted, since it proves no front end), logs a warning once per preview binding naming the fields and cookies, never what they held, and `billet check` states the contract and, where the control plane's metrics endpoint is configured, warns by reason whenever a count is not zero. A count is strong evidence, not proof: a client can send such a field itself. A minted token a client sent is not counted: it is the client's choice, not a front end's.

## Options considered

**A scanner with a last case.** Rejected above: two realistic deployments defeat any scanner, and adding a decoder for each closes one product's setting and leaves the claim open.

**An allowlist of forwarded fields.** It would drop every field an application's own script sets (`X-CSRF-Token`, `X-Requested-With`, its API's headers), which the edge cannot tell from a front end's, and it still forwards cookies and the request target. Rejected.

**Refusing a preview request that carries a front end's assertion.** It fails loudly, and ends the previews of every deployment whose front end covers the preview domain, today served safely for the front ends whose fields the edge knows. Rejected for counting and saying.

**A dedicated listener for previews (`server.edge.previews.listen`).** It would let an operator route the preview domain to an address no front end fronts, and is the natural shape of the contract's first requirement; but a second port behind the same front end proves nothing, and it is new configuration this decision does not need. Filed as #1223, not built.

**Issuer by issuer, without the audience.** Dropping every token of a trusted issuer is what broke applications on a shared identity provider. The audience is what makes a token the edge's.

## Consequences

- The edge's `Verifier` says the audience it verifies, so the `Authorization` check reads it rather than a copy of the configuration; `oidc.AudienceOf` reads a token's `aud` unverified, with the verifier's own bounds and rule.
- The broker's callback carries an allowlist of six parameters, `state` among them.
- `billet check` states the contract's three requirements for a deployment serving previews, and warns of the stripped count when it is not zero, or says it could not tell when the endpoint could not be read.
- ADR-040's amendment of 2026-12-01 keeps its account of billet's cookies, the hand-off and the readings of `Authorization`; its claim that a preview "carries none of billet's credentials to its guest" is this ADR's guarantee and contract.
