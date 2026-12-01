# The edge: sign-in and the API

The edge is the control plane's listener for browsers and programs: people sign in on it, and the app and programs read the HTTP API through it ([ADR-035](../reference/decisions/adr-035-control-plane-api.md), [ADR-036](../reference/decisions/adr-036-sign-in.md)). It is off unless `server.edge` names it, it is served by the controller only, and it serves nothing else of billet's.

## What it serves

| Route | Who | What |
|---|---|---|
| `GET /auth/github/start`, `/auth/github/callback` | anyone | sign in with the deployment's sign-in GitHub App |
| `GET /auth/oidc/<name>/start`, `/auth/oidc/<name>/callback` | anyone | sign in through a configured OpenID Connect issuer that has a client |
| `POST /auth/sign-out` | a signed-in browser | end its session; needs the public origin in `Origin` and the session's CSRF token in `X-Billet-CSRF` |
| `GET /api/v1/session` | a session or a bearer token | who the request is for and which repositories they see |
| `GET /api/v1/jobs` | a session or a bearer token | the jobs they may see, newest assignment first, narrowed by `repository`, `workflow`, `tier`, `since` and `until`, a page of `limit` (at most 200) at a time, continued by `cursor` |
| `GET /api/v1/jobs/<lease>` | a session or a bearer token | one job's record, as `billet jobs show --json` prints it, without what a repository reader is not shown |
| `GET /api/v1/openapi.json` | anyone | the API's OpenAPI document, the one the repository commits |
| `GET /healthz` | anyone | `ok` while this process serves the edge |

A person sees the jobs of the repositories the deployment serves that they may see: through the sign-in App, the repositories GitHub lists for them; through an issuer, the issuer's grant. Everything else, a job whose repository was never recorded included, is answered as if it did not exist. A request GitHub, an issuer or the ledger could not answer is refused with 503, never answered with less.

## Setting it up

1. **Create the sign-in GitHub App** on the organisation (or, for a repository target, the account) the deployment serves, under Settings, Developer settings, GitHub Apps: the callback URL `https://<your edge>/auth/github/callback`, "Expire user authorization tokens" left on, the webhook turned off, and under Repository permissions **Metadata: Read-only** and nothing else. Choose Metadata yourself: an App with no permission at all installs with no repositories, and nobody can sign in through it. Install it on all repositories (for a repository target, on that one repository). GitHub says a private key must be generated first; it need not be, and a sign-in App never needs one. Generate a client secret under the App's Credentials, where it is shown once. It is a separate App from the runner App on purpose: it never touches a runner, and the runner App never gains a person.
2. **Put the client secret in a file only the service account can read** (`install -m 0600 -o billet /dev/stdin /etc/billet/signin-client-secret`), or in an environment variable of the service's.
3. **Give the edge a certificate** if it will listen off this host, or bind it to loopback behind a proxy that terminates TLS. The service runs with no capabilities, so use a port above 1023.
4. **Add the block** to `billet.yaml` and restart the control plane:

```yaml
server:
  edge:
    listen: 0.0.0.0:8443
    allow_remote: true
    public_url: https://billet.example.com:8443
    tls: {cert_file: /etc/billet/edge.crt, key_file: /etc/billet/edge.key}
    github:
      client_id: Iv23liExample
      client_secret_file: /etc/billet/signin-client-secret
```

`public_url` is what a browser shows in its address bar, scheme, host and port, and nothing else; billet pins the sign-in redirect, its cookies and every `Origin` check to it. An edge that cannot be served, its address in use or its certificate or secret unreadable, is logged at Error and leaves the control plane scheduling; `journalctl -u billet-server` says why.

## Behind a proxy

Bind the edge to `127.0.0.1:8443` with no `tls`, terminate TLS in the proxy, and set `public_url` to the proxy's origin. The proxy must pass the `Origin`, `Cookie`, `Authorization` and `X-Billet-CSRF` headers through unchanged, and must not cache anything (every answer says `Cache-Control: no-store`).

## Trusting your own identity provider

An issuer under `server.edge.oidc` signs its subjects in, and programs present its tokens as `Authorization: Bearer`. Its subjects see its `grant`, which names organisations the deployment serves whole and repositories it serves, and can be limited to subjects carrying a claim:

```yaml
    oidc:
      - name: corp
        issuer: https://idp.example.com
        audience: billet
        client_id: billet-web
        client_secret_env: BILLET_OIDC_SECRET
        required_claim: {name: groups, value: ci-readers}
        grant: {owners: [acme]}
```

A bearer token must be signed by the issuer (RS256, ES256 or EdDSA), name `audience` in `aud`, and be unexpired; an ID token from a browser sign-in names `client_id` instead. Leave `client_id` out for an issuer that only vouches for programs.

## A workspace's previews

The edge serves each preview port of each running workspace at an origin of its own, `https://p<port>-<workspace id>.<domain>`, on the same listener ([ADR-040](../reference/decisions/adr-040-relay-channel-and-preview-edge.md)). The bytes reach the workspace through the relay channel its node dialled, so no node opens a port for them. A preview is its owner's alone. Only a port the workspace's network lists, and `server.workspaces.network.preview_ports` still allows, is reachable.

1. **Choose a domain that serves nothing but previews**, on a registrable domain of its own: `previews-acme.net`, not `previews.acme.com` beside `billet.acme.com`. The edge refuses a domain that is the public origin's host, around it, inside it, or shares its registrable domain, because a preview runs a workspace's code, and that code must reach no cookie of the control plane's.
2. **Point a wildcard DNS record** (`*.previews-acme.net`) at the edge.
3. **Get a wildcard certificate** for `*.<domain>`, and give its key the same mode as the edge's (`0600`, owned by the service account).
4. **Add the domain to the Public Suffix List** (publicsuffix.org). Off the list, a browser treats every preview under the domain as one site, so one workspace's code can set a cookie the next workspace's preview receives. `billet check` says whether the list this billet carries has the domain.
5. **Add the block** and restart the control plane:

```yaml
server:
  edge:
    # ... as above
    previews:
      domain: previews-acme.net
      tls: {cert_file: /etc/billet/previews.crt, key_file: /etc/billet/previews.key}
```

Behind a proxy that terminates TLS for the edge, leave `previews.tls` out and route `*.<domain>` to the same edge port; the proxy must pass `Host` through unchanged. On a loopback `http` edge for a browser on the same machine, use a domain under `localhost` (`previews.localhost`), which browsers resolve to this machine.

**How a person reaches a preview.**
- They open its URL. The edge sends the browser to the control plane's origin, which checks the signed-in person against the workspace. The browser then comes back with a one-time code, which only that browser can redeem, and is given a cookie for that preview alone. A link holding a code works for nobody else.
- The preview's session is bound to the person's control-plane session. Signing out, a revocation, a grant that no longer sees the workspace's repository, or the session's expiry ends it. The workspace being suspended, moved or destroyed ends every stream the preview has open; a preview session still authorised binds again when the workspace runs again.
- What reaches the application is the person's request without billet's credentials: its cookies, a billet token or a trusted issuer's bearer token, and a Cloudflare Access front end's headers and cookies. The application's own cookies and `Authorization` pass through, and so do requests from its other preview ports; a request from any other origin (another workspace's preview, another site) is refused, and a preview cannot register a service worker.
- Every answer is sent `Cache-Control: private, no-store`, and a development server's CDN cache headers (`CDN-Cache-Control`, `Surrogate-Control`, `X-Accel-Expires` and the like) are dropped. Turn proxy caching off for the preview domain in any proxy in front of the edge.

## Sessions and revoking them

A session lasts at most `session_lifetime` (12 hours by default). What a GitHub person may see is read again from GitHub every `authorization_recheck` (5 minutes): a repository they lose is gone from the first request after the next recheck, so within that interval, and a person who sees nothing served, or whose GitHub token is revoked, is signed out. The control plane keeps only hashes of what a browser holds, and the person's GitHub token only in memory, so after a restart or a failover a GitHub person signs in again; GitHub approves an App the person already authorised without asking, and asks again only if they revoked it ([the sign-in record](../reference/records/sign-in.md)).

```console
$ billet sessions list
$ billet sessions revoke 3f2a91c0
$ billet sessions revoke --subject octocat --issuer github
$ billet sessions revoke --all
```

A revoked session is refused on its next request, wherever it was revoked. The requests it had open on the controller end within about two seconds, when the edge's watch reads the revocation; one stamped by a clock further behind, or committed late, is found when the edge next checks every session it holds against those still standing: a check that begins 30 seconds after the last one finished, reads a long list over several looks, and after a read that failed begins again from the start 30 seconds later, so while one page of that list keeps failing, the sessions after it are not checked and are still refused on their next request.

## Keeping it private

Leave `allow_remote` off and reach the edge over your own network: a VPN, or an SSH tunnel to the loopback address (`ssh -L 8443:127.0.0.1:8443 controller`) with `public_url: https://localhost:8443` and a certificate for `localhost`, or `http://localhost:8443` with no TLS for a browser on the same machine.
